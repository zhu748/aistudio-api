export class ApiError extends Error {
  status: number
  detail: string

  constructor(status: number, detail: string) {
    super(detail)
    this.name = 'ApiError'
    this.status = status
    this.detail = detail
  }
}

const TOKEN_KEY = 'asp_api_token'

// 令牌存储：持久会话。3.17 曾改用 sessionStorage 避免「管理密码永久留存
// 浏览器」（XSS 窃取、无过期、共用设备残留），代价是浏览器重开就要重新
// 输密码。现在后端 /auth/session 签发与管理密码分离的随机会话令牌
// （30 天过期、换密码即全部失效、可服务端撤销），localStorage 持久化的
// 是这枚可撤销凭据而非密码本身——免密体验回归，安全考量不丢。
// 首次读取时顺带把 3.17 的 sessionStorage 令牌迁移过来。
let cachedToken: string | null = null
let tokenGeneration = 0

// 即使退出后又登录了相同凭据，也是新会话，旧请求不能替它注销。
export function getTokenGeneration(): number {
  return tokenGeneration
}

export function getToken(): string {
  if (cachedToken !== null) return cachedToken
  const legacy = sessionStorage.getItem(TOKEN_KEY)
  if (legacy) {
    sessionStorage.removeItem(TOKEN_KEY)
    try {
      localStorage.setItem(TOKEN_KEY, legacy)
    } catch {
      /* localStorage 不可用（隐私模式等）时退化为仅内存缓存 */
    }
    cachedToken = legacy
    return legacy
  }
  try {
    cachedToken = localStorage.getItem(TOKEN_KEY) || ''
  } catch {
    cachedToken = ''
  }
  return cachedToken
}

export function setToken(token: string): void {
  const trimmed = token.trim()
  tokenGeneration++
  cachedToken = trimmed
  try {
    if (trimmed) {
      localStorage.setItem(TOKEN_KEY, trimmed)
    } else {
      localStorage.removeItem(TOKEN_KEY)
    }
  } catch {
    /* 存储不可用时仅保留内存缓存 */
  }
  sessionStorage.removeItem(TOKEN_KEY)
}

type UnauthorizedHandler = () => void
let onUnauthorizedHandler: UnauthorizedHandler | null = null

export function setUnauthorizedHandler(handler: UnauthorizedHandler | null): void {
  onUnauthorizedHandler = handler
}

/** 构造带管理令牌的请求头（供 request 之外的裸 fetch 使用，如 blob 下载）。 */
export async function authHeaders(): Promise<Record<string, string>> {
  const token = getToken()
  return token ? { Authorization: `Bearer ${token}` } : {}
}

// 默认请求超时：fetch 本身没有超时，后端卡住时前端会无限等待
const DEFAULT_TIMEOUT_MS = 30000

/** request 额外支持的选项（不属于 RequestInit 的部分）。 */
export interface RequestOptions extends RequestInit {
  /** 覆盖默认超时（毫秒）。 */
  timeoutMs?: number
  acceptableStatuses?: number[]
  expectedStatus?: number
  /** 公开探测、密码交换和显式会话校验各自处理 401。 */
  logoutOn401?: boolean
}

async function readResponse<T>(
  url: string,
  options: RequestOptions,
  read: (response: Response) => Promise<T>,
): Promise<T> {
  const { timeoutMs, acceptableStatuses = [], expectedStatus, logoutOn401 = true, ...init } = options
  const headers = new Headers(init.headers || {})
  const token = getToken()
  const owner = tokenGeneration

  if (token && !headers.has('Authorization')) {
    headers.set('Authorization', `Bearer ${token}`)
  }

  if (!headers.has('Content-Type') && !(init.body instanceof FormData)) {
    headers.set('Content-Type', 'application/json')
  }

  if (!headers.has('Accept')) {
    headers.set('Accept', 'application/json')
  }

  // 调用方已自带 signal 时不覆盖，否则用 AbortController 施加默认超时
  let timeoutId: ReturnType<typeof setTimeout> | undefined
  let signal = init.signal
  if (!signal && typeof AbortController !== 'undefined') {
    const controller = new AbortController()
    timeoutId = setTimeout(() => controller.abort(), timeoutMs ?? DEFAULT_TIMEOUT_MS)
    signal = controller.signal
  }

  try {
    const response = await fetch(url, { ...init, headers, signal })

    if (expectedStatus !== undefined ? response.status !== expectedStatus : !response.ok && !acceptableStatuses.includes(response.status)) {
      if (response.status === 401 && logoutOn401 && owner === tokenGeneration
        && headers.get('Authorization') === (token ? `Bearer ${token}` : null)) {
        if (onUnauthorizedHandler) {
          onUnauthorizedHandler()
        } else {
          setToken('')
          if (typeof window !== 'undefined' && !window.location.pathname.startsWith('/login')) {
            const { pathname, search, hash } = window.location
            window.location.href = `/login?redirect=${encodeURIComponent(pathname + search + hash)}`
          }
        }
      }

      let errorDetail = `请求失败 (${response.status})`
      try {
        const errJson = await response.json()
        if (errJson && typeof errJson.detail === 'string') {
          errorDetail = errJson.detail
        } else if (errJson && typeof errJson.detail?.message === 'string') {
          // FastAPI 的 detail 可能是对象（本项目大量抛结构化 detail）
          errorDetail = errJson.detail.message
        } else if (errJson && typeof errJson.error?.message === 'string') {
          errorDetail = errJson.error.message
        }
      } catch {
        // ignore json parse error
      }
      throw new ApiError(response.status, errorDetail)
    }

    // 读取响应体也必须在超时窗口内：否则慢速滴流的响应体可以无限挂起
    return await read(response)
  } catch (err) {
    if (err instanceof DOMException && err.name === 'AbortError') {
      throw Object.assign(new ApiError(0, '请求超时，请稍后重试'), { cause: err })
    }
    throw err
  } finally {
    if (timeoutId !== undefined) clearTimeout(timeoutId)
  }

}

export function request<T>(url: string, options: RequestOptions = {}): Promise<T> {
  return readResponse(url, options, async (response) => {
    if (response.status === 204) return {} as T
    const text = await response.text()
    return text.trim() ? JSON.parse(text) as T : {} as T
  })
}

export function requestBlob(url: string, options: RequestOptions = {}) {
  return readResponse(url, options, async (response) => ({
    blob: await response.blob(),
    headers: response.headers,
  }))
}
