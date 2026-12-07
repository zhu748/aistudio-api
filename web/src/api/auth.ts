import { request } from './client.ts'
import type { AuthCheckResponse, SessionResponse } from '@/types'

export const authApi = {
  checkAuth(): Promise<AuthCheckResponse> {
    // 该请求处于路由守卫的关键路径上，超时不宜过长，
    // 否则服务不可达时整页导航会被挂起数十秒。
    return request<AuthCheckResponse>('/auth/check', { timeoutMs: 8000, expectedStatus: 200, logoutOn401: false })
  },

  /** 管理密码换取持久会话令牌（浏览器重开免密；密码错误返回 401）。 */
  createSession(password: string): Promise<SessionResponse> {
    return request<SessionResponse>('/auth/session', {
      method: 'POST',
      body: JSON.stringify({ password }),
      expectedStatus: 200,
      logoutOn401: false,
    })
  },

  /** 后台探测沿用普通请求的超时与当前会话 401 处理，不走显式令牌核验。 */
  probeSession(): Promise<void> {
    return request<void>('/auth/verify')
  },

  async revokeSession(token: string): Promise<void> {
    await request('/auth/session', {
      method: 'DELETE', timeoutMs: 8000, expectedStatus: 204, logoutOn401: false,
      headers: { Authorization: `Bearer ${token}` },
    })
  },

  async verifyToken(token: string): Promise<void> {
    await request('/auth/verify', {
      timeoutMs: 8000,
      expectedStatus: 204,
      logoutOn401: false,
      headers: {
        Authorization: `Bearer ${token}`,
      },
    })
  },
}
