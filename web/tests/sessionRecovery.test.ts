import { preserveGlobals } from './browserGlobals.ts'
import { afterEach, beforeEach, expect, test } from 'bun:test'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import { installSessionGuard, loginDestination } from '../src/router/sessionGuard.ts'
import { getToken, getTokenGeneration, request, setToken, setUnauthorizedHandler } from '../src/api/client.ts'
import { operationsApi } from '../src/api/operations.ts'
import { useAuthStore } from '../src/stores/auth.ts'

// Real store + request wrapper. Only fetch and browser storage are local fixtures.
const key = 'asp_api_token'
const restoreGlobals = preserveGlobals('localStorage', 'sessionStorage', 'fetch', 'window', 'document')
function install(k: string, value: unknown) {
  Object.defineProperty(globalThis, k, { configurable: true, writable: true, value })
}
function storage() {
  const values = new Map<string, string>()
  return { getItem: (k: string) => values.get(k) ?? null, setItem: (k: string, v: string) => values.set(k, v), removeItem: (k: string) => values.delete(k) }
}
const json = (status: number, data?: unknown) => new Response(data === undefined ? null : JSON.stringify(data), { status })
const enabled = () => json(200, { auth_enabled: true })
const session = (token: string) => json(200, { ok: true, token })
const mismatches: string[] = []
const steps: { path: string, reply: () => Response | Promise<Response> }[] = []
function next(path: string, reply: () => Response | Promise<Response>) { steps.push({ path, reply }) }
function hold(path: string) {
  let entered!: () => void, release!: (response: Response) => void
  const started = new Promise<void>(r => { entered = r })
  const pending = new Promise<Response>(r => { release = r })
  next(path, () => { entered(); return pending })
  return { started, release }
}

beforeEach(() => {
  install('localStorage', storage())
  install('sessionStorage', storage())
  install('fetch', (path: string) => {
    const step = steps.shift()
    if (step?.path !== path) mismatches.push(path)
    expect(step?.path).toBe(path)
    return step!.reply()
  })
  setActivePinia(createPinia())
  setToken('saved-A')
})
afterEach(() => {
  setUnauthorizedHandler(null)
  const unused = steps.splice(0)
  restoreGlobals()
  expect(unused).toEqual([])
  expect(mismatches.splice(0)).toEqual([])
})

async function check(auth: ReturnType<typeof useAuthStore>) {
  return await auth.checkAuth() === getTokenGeneration() ? auth.canAccess : null
}

test.each([
  ['503', () => json(503)], ['429', () => json(429)], ['403', () => json(403)],
  ['unconfirmed 200', () => json(200, {})], ['offline', () => { throw TypeError('offline') }],
  ['timeout', () => { throw new DOMException('timeout', 'AbortError') }],
] as const)('temporary verification result %s keeps storage, fails closed, then recovers', async (_, result) => {
  const auth = useAuthStore()
  next('/auth/check', enabled); next('/auth/verify', result)
  expect(await check(auth)).toBe(false)
  expect([auth.state, auth.canAccess, auth.token, getToken(), localStorage.getItem(key)]).toEqual(['unavailable', false, 'saved-A', 'saved-A', 'saved-A'])
  expect(auth.shouldRetryCheck()).toBe(false)
  next('/auth/check', enabled); next('/auth/verify', () => json(204))
  expect(await check(auth)).toBe(true)
  expect([auth.canAccess, auth.authEnabled, auth.token]).toEqual([true, true, 'saved-A'])
})

test('only explicit false opens without a session; failed check still permits independent 204 recovery', async () => {
  const auth = useAuthStore()
  next('/auth/check', () => json(503)); next('/auth/verify', () => json(204))
  expect(await check(auth)).toBe(true)
  auth.logout()
  for (const outcome of [json(200, {}), json(200, { auth_enabled: null }), json(503)]) {
    next('/auth/check', () => outcome)
    expect(await check(auth)).toBe(false)
    expect(auth.state).toBe('unavailable')
  }
  next('/auth/check', () => json(200, { auth_enabled: false }))
  expect(await check(auth)).toBe(true)
  expect([auth.state, auth.canAccess, auth.authEnabled]).toEqual(['open', true, false])
})

test('only an authoritative current verify 401 clears both stores, including legacy remnants', async () => {
  const auth = useAuthStore()
  sessionStorage.setItem(key, 'old')
  next('/auth/check', enabled); next('/auth/verify', () => json(401))
  expect(await check(auth)).toBe(false)
  expect([auth.state, auth.token, getToken(), localStorage.getItem(key), sessionStorage.getItem(key)]).toEqual(['required', '', '', null, null])
  next('/auth/check', enabled)
  expect(await check(auth)).toBe(false) // no further verify without a token
})

test('a stale tab clears its rejected token without removing a newer login persisted by another tab', async () => {
  const auth = useAuthStore()
  next('/auth/check', enabled)
  const verify = hold('/auth/verify')
  const checking = check(auth)
  await verify.started
  localStorage.setItem(key, 'other-tab-session')
  verify.release(json(401))
  expect(await checking).toBe(false)
  expect([auth.token, getToken(), localStorage.getItem(key)]).toEqual(['', '', 'other-tab-session'])
})

test.each(['check', 'verify'])('logout invalidates pending shared %s and disallows stale success', async phase => {
  const auth = useAuthStore()
  if (phase === 'verify') next('/auth/check', enabled)
  const held = hold('/auth/' + phase)
  const callers = [check(auth), check(auth), check(auth)]
  await held.started
  expect([auth.checking, auth.canAccess]).toEqual([true, false])
  auth.logout()
  held.release(phase === 'verify' ? json(204) : json(200, { auth_enabled: false }))
  expect(await Promise.all(callers)).toEqual([null, null, null])
  expect([auth.state, auth.token, localStorage.getItem(key)]).toEqual(['required', '', null])
})

test.each([204, 401, 503])('old verify %d and finally do not touch new login or clear its pending probe (same token value)', async status => {
  const auth = useAuthStore()
  next('/auth/check', enabled)
  const old = hold('/auth/verify'), p = check(auth)
  await old.started
  next('/auth/session', () => session('saved-A'))
  expect(await auth.login('fixture')).toBe('success')
  const current = hold('/auth/check'), q = check(auth)
  await current.started
  old.release(json(status))
  expect(await p).toBeNull()
  expect([auth.checking, auth.canAccess, auth.token, localStorage.getItem(key)]).toEqual([true, false, 'saved-A', 'saved-A'])
  const joined = check(auth)
  next('/auth/verify', () => json(204)); current.release(enabled())
  expect(await Promise.all([q, joined])).toEqual([true, true])
  expect(auth.state).toBe('verified')
})

test('password rejection does not revoke a saved token; status, transport and malformed success are not credential failures', async () => {
  const auth = useAuthStore()
  const cases = [
    [() => json(401), 'denied'], [() => json(429), 'limited'], [() => json(503), 'unavailable'],
    [() => { throw TypeError('offline') }, 'unavailable'], [() => session('  '), 'unavailable'],
  ] as const
  for (const [reply, expected] of cases) {
    next('/auth/session', reply)
    expect(await auth.login('fixture')).toBe(expected)
    expect([auth.token, localStorage.getItem(key), auth.canAccess]).toEqual(['saved-A', 'saved-A', false])
  }
  next('/auth/session', () => session('new-B'))
  expect(await auth.login('fixture')).toBe('success')
  expect([auth.token, getToken(), localStorage.getItem(key), auth.canAccess]).toEqual(['new-B', 'new-B', 'new-B', true])
})

test('late password response does not restore explicit logout', async () => {
  const auth = useAuthStore()
  const held = hold('/auth/session'), p = auth.login('fixture')
  await held.started; auth.logout(); held.release(session('obsolete'))
  expect(await p).toBe('superseded')
  expect([getToken(), auth.canAccess]).toEqual(['', false])
})

test('a caller signal preserves the request timeout and distinguishes caller cancellation', async () => {
  let currentSignal: AbortSignal
  install('fetch', (_url: string, init: RequestInit) => new Promise<Response>((_, reject) => {
    currentSignal = init.signal!
    currentSignal.addEventListener('abort', () => reject(currentSignal.reason), { once: true })
  }))

  const caller = new AbortController()
  await expect(request('/api/accounts', { signal: caller.signal, timeoutMs: 1 }))
    .rejects.toMatchObject({ status: 0, message: '请求超时，请稍后重试' })
  expect(caller.signal.aborted).toBe(false)

  const pending = request('/api/accounts', { signal: caller.signal })
  const reason = new Error('left view')
  caller.abort(reason)
  await expect(pending).rejects.toBe(reason)
  await expect(request('/api/accounts', { signal: caller.signal })).rejects.toBe(reason)
})

test('login and logout still update the session when browser storage is blocked', async () => {
  const unavailable = () => { throw new DOMException('storage blocked', 'SecurityError') }
  install('localStorage', { getItem: unavailable, setItem: unavailable, removeItem: unavailable })
  install('sessionStorage', { getItem: unavailable, removeItem: unavailable })
  const auth = useAuthStore()
  next('/auth/session', () => session('memory-only'))
  expect(await auth.login('fixture')).toBe('success')
  expect([auth.state, auth.token, getToken()]).toEqual(['verified', 'memory-only', 'memory-only'])
  auth.logout()
  expect([auth.state, auth.token, getToken()]).toEqual(['required', '', ''])
})

test.each([true, false])('ordinary 401 ownership with registered handler=%s, including fallback redirect', async registered => {
  const auth = useAuthStore()
  const location = { pathname: '/accounts', search: '?n=2', hash: '#detail', href: '' }
  install('window', { location })
  let redirects = 0
  if (registered) setUnauthorizedHandler(() => { redirects++; auth.logout() })
  const old = hold('/api/accounts'), p = request('/api/accounts')
  await old.started; auth.logout()
  next('/auth/session', () => session('saved-A')); expect(await auth.login('fixture')).toBe('success')
  old.release(json(401))
  await expect(p).rejects.toMatchObject({ status: 401 })
  next('/api/accounts', () => json(403))
  await expect(request('/api/accounts')).rejects.toMatchObject({ status: 403 })
  expect([getToken(), auth.canAccess, redirects, location.href]).toEqual(['saved-A', true, 0, ''])
  next('/api/accounts', () => json(401))
  await expect(request('/api/accounts')).rejects.toMatchObject({ status: 401 })
  expect([getToken(), localStorage.getItem(key), redirects, location.href]).toEqual(['', null, registered ? 1 : 0, registered ? '' : '/login?redirect=%2Faccounts%3Fn%3D2%23detail'])
})

test('a diagnostic passes cancellation to fetch; a current 401 still ends the session', async () => {
  const auth = useAuthStore()
  const controller = new AbortController()
  const held = Promise.withResolvers<Response>()
  const posts: RequestInit[] = []
  install('fetch', (path: string, init: RequestInit) => {
    expect(path).toBe('/api/proxies/test')
    posts.push(init)
    return posts.length === 1 ? held.promise : Promise.resolve(json(401))
  })
  setUnauthorizedHandler(() => auth.logout())
  const old = operationsApi.testProxy({ proxy_url: '' }, controller.signal)
  controller.abort()
  expect(posts[0].signal?.aborted).toBe(true)
  held.resolve(json(401))
  await expect(old).rejects.toMatchObject({ name: 'AbortError' })
  expect(getToken()).toBe('saved-A')
  await expect(operationsApi.testProxy({})).rejects.toMatchObject({ status: 401 })
  expect(getToken()).toBe('')
  expect(posts.map(p => [p.method, p.body])).toEqual([['POST', '{"proxy_url":""}'], ['POST', '{}']])
})

function testRouter() {
  const component = { render() { return null } }
  const router = createRouter({ history: createMemoryHistory(), routes: [
    { path: '/', name: 'dashboard', component },
    { path: '/login', name: 'login', meta: { public: true }, component },
    { path: '/accounts', name: 'accounts', component },
    { path: '/:pathMatch(.*)*', redirect: '/' },
  ] })
  installSessionGuard(router)
  return router
}

test.each(['logout', 'new login'])('an old navigation cannot adopt the decision of a different generation (%s)', async action => {
  const router = testRouter(), auth = useAuthStore()
  next('/auth/check', enabled); next('/auth/verify', () => json(503))
  await router.push('/accounts?from=initial')
  const login = router.currentRoute.value.fullPath
  expect(router.currentRoute.value.name).toBe('login')
  next('/auth/check', enabled)
  const held = hold('/auth/verify'), probe = check(auth)
  await held.started
  const joined = new Promise<void>(resolve => {
    const off = auth.$onAction(({ name }) => { if (name === 'checkAuth') { off(); resolve() } })
  })
  const navigation = router.push('/accounts?from=obsolete')
  await joined
  if (action === 'logout') auth.logout()
  else {
    next('/auth/session', () => session('new-B'))
    expect(await auth.login('fixture')).toBe('success')
  }
  held.release(json(204))
  expect(await probe).toBeNull()
  await navigation
  expect(router.currentRoute.value.fullPath).toBe(login)
  expect(auth.state).toBe(action === 'logout' ? 'required' : 'verified')
})

test('a cancelled navigation preserves the title of the displayed page', async () => {
  const component = { render() { return null } }
  install('document', { title: 'initial' })
  const router = createRouter({ history: createMemoryHistory(), routes: [
    { path: '/', name: 'dashboard', meta: { title: '控制面板' }, component },
    { path: '/settings', name: 'settings', meta: { title: '系统配置' }, component },
  ] })
  useAuthStore().state = 'verified'
  installSessionGuard(router)
  await router.push('/')
  expect(document.title).toBe('控制面板 - AI Studio Gateway')
  router.beforeEach(to => to.name !== 'settings')
  await router.push('/settings')
  expect(router.currentRoute.value.name).toBe('dashboard')
  expect(document.title).toBe('控制面板 - AI Studio Gateway')
})

test('login redirect uses the original in-app destination, not the login page itself', async () => {
  const router = testRouter(), target = '/accounts?filter=a+b#detail'
  next('/auth/check', enabled); next('/auth/verify', () => json(204))
  await router.push({ name: 'login', query: { redirect: target } })
  expect(router.currentRoute.value.fullPath).toBe(target)
  expect(router.currentRoute.value.query.filter).toBe('a b')
  for (const raw of ['/login?redirect=/accounts', 'https://other.invalid/', '/not-found', ['/accounts']]) {
    expect(loginDestination(router, raw)).toBe('/')
  }
})

test.each([false, true])('unconfigured mode is never an open console (auth_enabled %s)', async flag => {
  const auth = useAuthStore()
  next('/auth/check', () => json(200, { auth_enabled: flag, mode: 'unconfigured' }))
  expect(await check(auth)).toBe(false)
  expect(auth.state).toBe('unconfigured')
  expect(getToken()).toBe('saved-A')
})

test.each([204, 503])('explicit logout immediately clears local state, reports server status %s', async status => {
  const auth = useAuthStore()
  let release!: () => void
  const pending = new Promise<void>(resolve => { release = resolve })
  let sent: unknown[] = []
  install('fetch', async (path: string, init: RequestInit) => {
    sent = [path, init.method, new Headers(init.headers).get('Authorization')]
    await pending
    return json(status)
  })
  const result = auth.endSession()
  expect(auth.canAccess).toBe(false)
  expect(getToken()).toBe('')
  expect(sent).toEqual(['/auth/session', 'DELETE', 'Bearer saved-A'])
  setToken('next-session')
  release()
  expect(await result).toBe(status === 204)
  expect(getToken()).toBe('next-session')
})
