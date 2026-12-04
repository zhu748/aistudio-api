import { onMounted, onUnmounted } from 'vue'

// 旧页面/筛选已被替换：既不是当前页面刷新成功，也不是需要提示的失败。
export const refreshSuperseded = Symbol('refreshSuperseded')

type Refresh = () => unknown | Promise<unknown>
const handlers = new Set<Refresh>()

export function usePageRefresh(refresh: Refresh) {
  onMounted(() => handlers.add(refresh))
  onUnmounted(() => handlers.delete(refresh))
}

export async function refreshCurrentPage(): Promise<boolean | typeof refreshSuperseded> {
  const results = await Promise.allSettled([...handlers].map((refresh) => refresh()))
  if (results.some(result => result.status === 'fulfilled' && result.value === refreshSuperseded))
    return refreshSuperseded
  return results.every((result) => result.status === 'fulfilled' && result.value !== false)
}
