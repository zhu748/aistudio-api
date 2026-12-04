import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import { authApi } from '@/api/auth.ts'
import { ApiError, getToken, getTokenGeneration, setToken } from '@/api/client.ts'

type SessionState = 'unchecked' | 'checking' | 'open' | 'required' | 'verified' | 'unavailable'
type LoginResult = 'success' | 'denied' | 'limited' | 'unavailable' | 'superseded'
const CHECK_RETRY_COOLDOWN_MS = 5000

export const useAuthStore = defineStore('auth', () => {
  const token = ref(getToken())
  const state = ref<SessionState>('unchecked')
  const canAccess = computed(() => state.value === 'open' || state.value === 'verified')
  const authEnabled = computed(() => state.value === 'required' || state.value === 'verified')
  const checking = computed(() => state.value === 'checking')
  let pending: Promise<number> | undefined
  let retryAt = 0
  let loginAttempt = 0

  function shouldRetryCheck(): boolean {
    return state.value === 'unavailable' && Date.now() >= retryAt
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

  // 返回有权决定本次导航的会话代（放行与否另见 canAccess）。旧结果只会带回旧代。
  async function probe(owner: number): Promise<number> {
    let enabled: boolean | undefined
    try {
      enabled = (await authApi.checkAuth())?.auth_enabled
    } catch {
      // 公开探测失败不能当作免密；若有已存会话，仍可用独立的 verify 确认。
    }
    if (owner !== getTokenGeneration()) return owner
    if (enabled === false) {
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

  return { token, state, canAccess, authEnabled, checking, shouldRetryCheck, checkAuth, login, logout }
})
