import { computed, shallowRef } from 'vue'
import { stringifyQuery, useLink, useRouter, type LocationQueryRaw, type RouteLocationRaw } from 'vue-router'

// The account and key distributions share a time range. Keep real anchors,
// but don't mount router state for every row on each dashboard visit.
export function useUsageLinks(by: () => 'accounts' | 'keys', query: () => LocationQueryRaw) {
  const router = useRouter()
  const destination = shallowRef<RouteLocationRaw>('/requests')
  const { navigate } = useLink({ to: destination })
  const prefix = computed(() => '/requests?' + stringifyQuery(query()) + '&')

  function filter(id: string) {
    return by() === 'accounts'
      ? { account_id: id === '未调度' ? '__unassigned__' : id }
      : { key_id: id === '匿名' ? '__anonymous__' : id }
  }

  function target(id: string) {
    return { path: '/requests', query: { ...query(), ...filter(id) } }
  }

  function href(id: string) {
    // Absolute path, no hash, and a nonempty common query (time or model).
    if (router.options.stringifyQuery) return router.resolve(target(id)).href
    return router.options.history.createHref(prefix.value + stringifyQuery(filter(id)))
  }

  function open(event: MouseEvent, id: string) {
    destination.value = target(id)
    return navigate(event)
  }

  return { href, open }
}
