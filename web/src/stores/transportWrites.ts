import { defineStore } from 'pinia'
import { computed, onScopeDispose, ref } from 'vue'
import { ApiError, getTokenGeneration } from '@/api/client.ts'

// Independent forms: a field revision and a document revision are not interchangeable.
// Only the submitting session and detached-write invalidations survive navigation.
const channel = () => ({ pending: null as number | null, revision: 0 })
export const useTransportWrites = defineStore('transportWrites', {
  state: () => ({ reconnect: channel(), keepalive: channel() }),
})

export function useTransportWrite(card: 'reconnect' | 'keepalive') {
  const state = useTransportWrites()[card]
  const session = getTokenGeneration()
  let attached = true
  onScopeDispose(() => { attached = false })
  const active = () => attached && session === getTokenGeneration()
  const pending = computed(() => state.pending === session)
  const revision = () => state.revision
  const checked = ref(revision())
  const unchecked = computed(() => checked.value !== revision())
  const tentative = computed(() => pending.value || unchecked.value)

  async function submit<T>(send: () => Promise<T>, accept: (data: T) => void, failed: (err: unknown) => void) {
    if (!active() || tentative.value) return
    state.pending = session
    try {
      const data = await send()
      if (active()) accept(data)
      else if (session === getTokenGeneration()) state.revision++
    } catch (err) {
      if (active()) failed(err)
      else if (session === getTokenGeneration() &&
        (!(err instanceof ApiError) || err.status === 0 || err.status === 408 || err.status === 409 || err.status >= 500)) {
        // A conflict implies a stale snapshot; an uncertain response may
        // hide a committed write. Verify with GET, never replay the PUT.
        state.revision++
      }
    } finally {
      if (pending.value) state.pending = null
    }
  }

  return { active, pending, tentative, unchecked, revision, submit, verified: () => { checked.value = revision() } }
}
