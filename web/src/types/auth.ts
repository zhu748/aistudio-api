export type AuthMode = 'open' | 'unconfigured' | 'password' | 'api_key'

export interface AuthCheckResponse {
  auth_enabled: boolean
  mode?: AuthMode
}

/** POST /auth/session 响应：持久会话令牌（expires_at 为 Unix 秒，null 表示不过期）。 */
export interface SessionResponse {
  ok: boolean
  token: string
  mode?: AuthMode
  expires_at: number | null
}
