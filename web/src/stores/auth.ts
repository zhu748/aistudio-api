import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import type { AuthMode } from '@/types/auth.ts'
import { authApi } from '@/api/auth.ts'
import { ApiError, getToken, getTokenGeneration, setToken } from '@/api/client.ts'

type SessionState = 'unchecked' | 'checking' | 'open' | 'required' | 'verified' | 'unavailable' | 'unconfigured'
type LoginResult = 'success' | 'denied' | 'limited' | 'unavailable' | 'superseded'
const CHECK_RETRY_COOLDOWN_MS = 5000

export const useAuthStore = defineStore('auth', () => {
  const token = ref(getToken())
  const mode = ref<AuthMode>()
  const state = ref<SessionState>('unchecked')
  const canAccess = computed(() => state.value === 'open' || state.value === 'verified')
  const authEnabled = computed(() => state.value === 'required' || state.value === 'verified')
  const checking = computed(() => state.value === 'checking')
  let pending: Promise<number> | undefined
  let retryAt = 0
  let loginAttempt = 0

  function shouldRetryCheck(): boolean {
    return (state.value === 'unavailable' || state.value === 'unconfigured') && Date.now() >= retryAt
  }

  function replaceSession(value: string) {
    setToken(value)
    token.value = getToken()
    pending = undefined
    state.value = token.value ? 'verified' : 'required'
  }

  function logout() {
    replaceSession('')
  }

  // Explicit logout revokes the exact old token. A failed network call must not
  // keep this browser signed in, or clear a newer login when the call settles.
  async function endSession(): Promise<boolean> {
    const previous = getToken()
    logout()
    if (!previous) return true
    try {
      await authApi.revokeSession(previous)
      return true
    } catch {
      return false
    }
  }

  // 返回有权决定本次导航的会话代（放行与否另见 canAccess）。旧结果只会带回旧代。
  async function probe(owner: number): Promise<number> {
    let enabled: boolean | undefined
    let nextMode: AuthMode | undefined
    try {
      const response = await authApi.checkAuth()
      enabled = response?.auth_enabled
      nextMode = response?.mode
    } catch {
      // 公开探测失败不能当作免密；若有已存会话，仍可用独立的 verify 确认。
    }
    if (owner !== getTokenGeneration()) return owner
    mode.value = nextMode
    if (nextMode === 'unconfigured') {
      retryAt = Date.now() + CHECK_RETRY_COOLDOWN_MS
      state.value = 'unconfigured'
      return owner
    }
    if (enabled === false && (nextMode === undefined || nextMode === 'open')) {
      state.value = 'open'
      return owner
    }
    if (token.value) {
      try {
        await authApi.verifyToken(token.value)
        if (owner !== getTokenGeneration()) return owner
        state.value = 'verified'
        return owner
      } catch (error) {
        if (owner !== getTokenGeneration()) return owner
        if (error instanceof ApiError && error.status === 401) {
          logout()
          return getTokenGeneration() // 当前 401 刚结束旧代；应在新状态下进入登录页。
        }
      }
    } else if (enabled === true) {
      state.value = 'required'
      return owner
    }

    retryAt = Date.now() + CHECK_RETRY_COOLDOWN_MS
    state.value = 'unavailable'
    return owner
  }

  function checkAuth(): Promise<number> {
    if (pending) return pending
    const owner = getTokenGeneration()
    state.value = 'checking'
    pending = probe(owner).finally(() => {
      if (owner === getTokenGeneration()) pending = undefined
    })
    return pending
  }

  async function login(password: string): Promise<LoginResult> {
    const trimmed = password.trim()
    if (!trimmed) return 'denied'
    const owner = getTokenGeneration()
    const attempt = ++loginAttempt
    const isCurrent = () => owner === getTokenGeneration() && attempt === loginAttempt
    try {
      const session = await authApi.createSession(trimmed)
      if (!isCurrent()) return 'superseded'
      if (session?.ok !== true || typeof session.token !== 'string' || !session.token.trim()) return 'unavailable'
      if (session.mode) mode.value = session.mode
      replaceSession(session.token)
      return 'success'
    } catch (error) {
      if (!isCurrent()) return 'superseded'
      if (error instanceof ApiError) {
        if (error.status === 401) return 'denied'
        if (error.status === 429) return 'limited'
      }
      return 'unavailable'
    }
  }

  return { token, mode, state, canAccess, authEnabled, checking, shouldRetryCheck, checkAuth, login, logout, endSession }
})
