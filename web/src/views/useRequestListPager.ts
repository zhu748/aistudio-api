import { computed, nextTick, shallowRef } from 'vue'
import type { Page } from '@/api/operations.ts'

export const requestListPageSize = 50
const pageCount = (total: number) => Math.max(1, Math.ceil(total / requestListPageSize))

type Position = { scope: string; page: number }
type Correction = Position & { feedback?: AbortSignal; read?: Promise<boolean> }

export function useRequestListPager<T>(
  submitted: () => Position,
  replacePage: (page: number) => unknown,
  reload: (feedback?: AbortSignal) => Promise<boolean>,
) {
  const displayed = shallowRef<(Page<T> & { scope: string }) | null>(null)
  const pages = computed(() => pageCount(displayed.value?.total ?? 0))
  const sameFilters = computed(() => displayed.value?.scope === submitted().scope)

  let correction: Correction | null = null

  // URL 的 watcher 是纠正后唯一的读取方。刷新等待这一份结果，而不是把越界的 200 当成成功。
  function loadRoute() {
    const requested = submitted()
    const next = correction
    if (!next || next.feedback?.aborted || next.scope !== requested.scope || next.page !== requested.page)
      return reload()
    correction = null
    next.read = reload(next.feedback)
    return next.read
  }

  async function correct(scope: string, page: number, feedback?: AbortSignal) {
    const following: Correction = { scope, page, feedback }
    correction = following
    try {
      if (await replacePage(page)) return false
      await nextTick()
      return following.read ?? false
    } finally {
      if (correction === following) correction = null
    }
  }

  // 越界响应不代表可显示的一页；保留上一次完整结果，直到末页真正读到。
  function accept(result: Page<T>, scope: string, feedback?: AbortSignal) {
    if (feedback?.aborted || scope !== submitted().scope || result.page !== submitted().page) return false
    const last = pageCount(result.total)
    if (result.page > last) return correct(scope, last, feedback)
    displayed.value = { ...result, scope }
    return true
  }

  function target(delta: -1 | 1) {
    if (!displayed.value || !sameFilters.value) return null
    const page = displayed.value.page + delta
    return page >= 1 && page <= pages.value ? page : null
  }

  function turn(delta: -1 | 1) {
    const page = target(delta)
    if (page === null) return
    // 同一 URL 不会触发路由 watch；上次提交的页失败时须显式重试。
    return page === submitted().page ? reload() : replacePage(page)
  }

  return { displayed, pages, sameFilters, accept, target, turn, loadRoute }
}
