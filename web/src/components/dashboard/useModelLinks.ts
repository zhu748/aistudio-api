import { computed, shallowRef, type ComputedRef } from 'vue'
import { stringifyQuery, useLink, useRouter, type RouteLocationRaw } from 'vue-router'
import type { ModelStatItem } from '@/types/stats.ts'

type Bounds = { since?: number; until?: number }
type Ranked = ComputedRef<[string, ModelStatItem][]>
type Models = Bounds & { rows: { name: string; row: ModelStatItem; links: ModelLinks }[] }
export type ModelLinks = ReturnType<typeof modelLinks>

const failedFilter = { result: 'failed' }
const failureSuffix = '&' + stringifyQuery(failedFilter)

function modelLinks(router: ReturnType<typeof useRouter>, name: string, { since, until }: Bounds) {
  const query = {
    model: name === '未识别模型' ? '__unknown__' : name,
    ...(since != null ? { since: String(since) } : {}),
    ...(until != null ? { until: String(until) } : {}),
  }
  if (router.options.stringifyQuery) return {
    query,
    href: router.resolve({ path: '/requests', query }).href,
    failedHref: router.resolve({ path: '/requests', query: { ...query, ...failedFilter } }).href,
  }
  // Both targets use the same absolute path, no hash and a model query.
  const fullPath = '/requests?' + stringifyQuery(query)
  const { history } = router.options
  return { query, href: history.createHref(fullPath), failedHref: history.createHref(fullPath + failureSuffix) }
}

// One router binding per table. Reuse only links for models still shown in
// the same time window. A custom serializer may have other dependencies.
export function useModelLinks(ranked: Ranked, bounds: Bounds) {
  const router = useRouter()
  const destination = shallowRef<RouteLocationRaw>('/requests')
  const { navigate } = useLink({ to: destination })
  const models = computed((previous?: Models): Models => {
    const { since, until } = bounds
    const reuse = !router.options.stringifyQuery && previous && previous.since === since && previous.until === until
      ? new Map(previous.rows.map(({ name, links }) => [name, links])) : undefined
    const rows = ranked.value.map(([name, row]) => ({
      name, row, links: reuse?.get(name) ?? modelLinks(router, name, bounds),
    }))
    return { since, until, rows }
  })

  function open(event: MouseEvent, { query }: ModelLinks, failed = false) {
    destination.value = { path: '/requests', query: failed ? { ...query, ...failedFilter } : query }
    return navigate(event)
  }

  return { models, open }
}
