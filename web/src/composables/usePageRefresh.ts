import { computed, onMounted, onScopeDispose, onUnmounted, shallowRef, watch, type WatchSource } from 'vue'

// 旧页面/筛选已被替换：既不是当前页面刷新成功，也不是需要提示的失败。
export const refreshSuperseded = Symbol('refreshSuperseded')

type Refresh = () => unknown | Promise<unknown>
const handlers = new Set<Refresh>()

export function usePageRefresh(refresh: Refresh) {
  onMounted(() => handlers.add(refresh))
  onUnmounted(() => handlers.delete(refresh))
}

export async function refreshCurrentPage(): Promise<boolean | typeof refreshSuperseded> {
  const results = await Promise.allSettled([...handlers].map(async (refresh) => refresh()))
  if (results.some(result => result.status === 'fulfilled' && result.value === refreshSuperseded))
    return refreshSuperseded
  return results.every((result) => result.status === 'fulfilled' && result.value !== false)
}

// Watch page identity, not every query change (e.g. opening request details).
// A settings category or history entry can change without a new route name.
export function useRefreshFeedback(page: WatchSource | WatchSource[], report: (ok: boolean) => void) {
  const pending = shallowRef<symbol>()
  const abandon = () => { pending.value = undefined }
  watch(Array.isArray(page) ? page : [page], abandon, { flush: 'sync' })
  onScopeDispose(abandon)

  async function refresh() {
    if (pending.value) return
    const owner = Symbol()
    pending.value = owner
    const result = await refreshCurrentPage()
    if (pending.value !== owner) return
    pending.value = undefined
    if (result !== refreshSuperseded) report(result)
  }

  return { refreshing: computed(() => pending.value !== undefined), refresh }
}
