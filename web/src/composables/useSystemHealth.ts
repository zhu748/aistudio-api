import { ref } from 'vue'
import { request } from '@/api/client.ts'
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

  async function check() {
    try {
      const result = await request<Readiness>('/api/ready', {
        timeoutMs: 6000,
        acceptableStatuses: [503],
      })
      // A reverse proxy may serve its own 503 JSON without the gateway's readiness fields.
      if (typeof result?.ready === 'boolean') {
        readiness.value = result
        state.value = result.ready ? 'online' : 'degraded'
        return true
      }
    } catch {
      // Use liveness as a fallback if readiness failed or timed out.
    }
    readiness.value = null
    try {
      await request<HealthCheckResponse>('/health', { timeoutMs: 8000 })
      state.value = 'degraded'
    } catch {
      state.value = 'offline'
    }
    return false
  }

  usePolling(check, intervalMs, { immediate: true })

  return { state, readiness }
}
