import { onScopeDispose, ref } from 'vue'
import { getTokenGeneration, request } from '@/api/client.ts'
import type { HealthCheckResponse } from '@/types'
import { usePolling } from './usePolling.ts'

export type SystemHealthState = 'checking' | 'online' | 'degraded' | 'offline'

interface Readiness {
  ready: boolean
  available_accounts?: number
  enabled_accounts?: number
  credential_errors?: number
  signer_ok?: boolean
  signer_starting?: boolean
}

/**
 * 优先检查就绪状态，失败时用 /health 区分服务降级与离线。
 * 页面不可见时自动暂停，恢复可见时自动探测。
 */
export function useSystemHealth(intervalMs = 15000) {
  const state = ref<SystemHealthState>('checking')
  const readiness = ref<Readiness | null>(null)

  const session = getTokenGeneration()
  const lifetime = new AbortController()
  const { signal } = lifetime
  onScopeDispose(() => lifetime.abort())

  // 串行轮询：隐藏后旧读即使在恢复可见后才返回，也只等下一轮，不再补查或更新。
  let retired = false
  const current = () => !retired && !signal.aborted && session === getTokenGeneration() && !document.hidden

  async function check() {
    retired = false
    if (!current()) return
    let result: Readiness | undefined
    try {
      result = await request<Readiness>('/api/ready', {
        signal,
        timeoutMs: 6000,
        acceptableStatuses: [503],
      })
    } catch {
      // Use liveness as a fallback if readiness failed or timed out.
    }
    if (!current()) return
    // A reverse proxy may serve its own 503 JSON without the gateway's readiness fields.
    if (typeof result?.ready === 'boolean') {
      readiness.value = result
      state.value = result.ready ? 'online' : 'degraded'
      return true
    }
    readiness.value = null
    state.value = 'checking'
    let status: SystemHealthState
    try {
      await request<HealthCheckResponse>('/health', { signal, timeoutMs: 8000 })
      status = 'degraded'
    } catch {
      status = 'offline'
    }
    if (!current()) return
    state.value = status
    return false
  }

  usePolling(check, intervalMs, { onHidden: () => { retired = true } })

  return { state, readiness }
}
