export class ApiError extends Error {
  constructor(readonly status: number, message: string, readonly code?: string) {
    super(message)
    this.name = 'ApiError'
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
  try {
    cachedToken = localStorage.getItem(TOKEN_KEY) || ''
  } catch {
    cachedToken = ''
  }
  if (!cachedToken) {
    try {
      const legacy = sessionStorage.getItem(TOKEN_KEY)
      if (legacy) {
        cachedToken = legacy
        localStorage.setItem(TOKEN_KEY, legacy)
        sessionStorage.removeItem(TOKEN_KEY)
      }
    } catch {
      /* 浏览器可能禁止访问存储。已读到的令牌仍可用于本次会话。 */
    }
  }
  return cachedToken
}

export function setToken(token: string): void {
  const previous = cachedToken
  const trimmed = token.trim()
  tokenGeneration++
  cachedToken = trimmed
  try {
    if (trimmed) {
      localStorage.setItem(TOKEN_KEY, trimmed)
    } else if (previous === null || localStorage.getItem(TOKEN_KEY) === previous) {
      // Another tab may have saved a newer session while this one was open.
      localStorage.removeItem(TOKEN_KEY)
    }
  } catch {
    /* 存储不可用时仅保留内存缓存 */
  }
  try {
    sessionStorage.removeItem(TOKEN_KEY)
  } catch {
    /* 浏览器可能禁止访问会话存储。 */
  }
}

type UnauthorizedHandler = () => void
let onUnauthorizedHandler: UnauthorizedHandler | null = null

export function setUnauthorizedHandler(handler: UnauthorizedHandler | null): void {
  onUnauthorizedHandler = handler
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

  const callerSignal = init.signal
  const controller = new AbortController()
  const signal = controller.signal
  const abortFromCaller = () => controller.abort(callerSignal?.reason)
  let timedOut = false
  if (callerSignal?.aborted) abortFromCaller()
  else callerSignal?.addEventListener('abort', abortFromCaller, { once: true })
  const timeoutId = setTimeout(() => {
    if (signal.aborted) return
    timedOut = true
    controller.abort()
  }, timeoutMs ?? DEFAULT_TIMEOUT_MS)

  try {
    if (signal.aborted) throw signal.reason
    const response = await fetch(url, { ...init, headers, signal })
    if (signal.aborted) throw signal.reason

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
      let errorCode: string | undefined
      try {
        const errJson = await response.json()
        if (typeof errJson?.code === 'string') errorCode = errJson.code
        if (typeof errJson?.detail === 'string') {
          errorDetail = errJson.detail
        } else if (typeof errJson?.detail?.message === 'string') {
          // 后端 detail 可能是对象（本项目大量返回结构化 detail）
          errorDetail = errJson.detail.message
        } else if (typeof errJson?.error?.message === 'string') {
          errorDetail = errJson.error.message
        } else if (typeof errJson?.message === 'string') {
          errorDetail = errJson.message
        }
      } catch {
        // ignore json parse error
      }
      throw new ApiError(response.status, errorDetail, errorCode)
    }

    // 读取响应体也必须在超时窗口内：否则慢速滴流的响应体可以无限挂起
    const result = await read(response)
    if (signal.aborted) throw signal.reason
    return result
  } catch (err) {
    if (timedOut) {
      throw Object.assign(new ApiError(0, '请求超时，请稍后重试'), { cause: err })
    }
    if (signal.aborted) throw signal.reason
    throw err
  } finally {
    clearTimeout(timeoutId)
    callerSignal?.removeEventListener('abort', abortFromCaller)
  }
}

export function request<T>(
  url: string, options: RequestOptions = {}, parse: (text: string) => unknown = JSON.parse,
): Promise<T> {
  return readResponse(url, options, async (response) => {
    if (response.status === 204) return {} as T
    const text = await response.text()
    return text.trim() ? parse(text) as T : {} as T
  })
}

export function requestBlob(url: string, options: RequestOptions = {}) {
  return readResponse(url, options, async (response) => ({
    blob: await response.blob(),
    headers: response.headers,
  }))
}
