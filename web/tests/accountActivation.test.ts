import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { createPinia, disposePinia, setActivePinia } from 'pinia'
import { getToken, setToken } from '../src/api/client.ts'
import { useAccountsStore } from '../src/stores/accounts.ts'
import { useToastStore } from '../src/stores/toast.ts'

const root = '/api/accounts'
const activate = root + '/activate/checked'
const row = (id: string) => ({
  id, name: id, enabled: true, group: 'default', notes: 'private', auth_user: '0',
  email: null, created_at: '', edit_instance: id.repeat(32),
})
const [a, b, c] = ['a', 'b', 'c'].map(row)
const selected = (target = a, version = '1') => ({ ...target, active_revision: version.repeat(32) })
const request = (target = b, version = '1') => ({
  id: target.id, expected_instance: target.edit_instance, expected_active_revision: version.repeat(32),
})
const receipt = (target = b, version = '1') => ({
  ok: true, id: target.id, edit_instance: target.edit_instance, previous_revision: version.repeat(32),
})

const token = getToken()
let pinia: ReturnType<typeof createPinia>
afterEach(() => {
  mock.restore()
  disposePinia(pinia)
  setToken(token)
})

async function setup() {
  pinia = createPinia()
  setActivePinia(pinia)
  const store = useAccountsStore()
  const toast = useToastStore()
  const calls = [] as string[]
  const writes: unknown[] = []
  const api = {
    read: (): Response | Promise<Response> => Response.json(selected()),
    post: (): Response | Promise<Response> => Response.json(receipt()),
    list: () => Response.json([a,b,c]),
  }
  spyOn(globalThis, 'fetch').mockImplementation(async (url, init) => {
    calls.push(String(url))
    if (url === activate && init?.method === 'POST') {
      writes.push(JSON.parse(String(init.body)))
      return api.post()
    }
    if (url === root) return api.list()
    if (url === root + '/active') return api.read()
    if (url === '/rotation') return Response.json({ enabled: true, mode: '', accounts: {} })
    throw Error('unexpected request: ' + url)
  })
  expect(await store.fetchAll()).toBe(true)
  calls.length = 0
  return { store, toast, calls, writes, api }
}

const refresh = [root, root + '/active', '/rotation']

test('selection is shared by all rows through the write and readback, with no optimistic assignment', async () => {
  const { store, toast, calls, writes, api } = await setup()
  const post = Promise.withResolvers<Response>()
  const read = Promise.withResolvers<Response>()
  api.post = () => post.promise
  api.read = () => read.promise
  const first = store.activateAccount(b)
  await store.activateAccount(c)
  expect(store.activatingId).toBe(b.id)
  expect(calls).toEqual([activate])
  post.resolve(Response.json(receipt()))
  await Bun.sleep(0)
  await store.activateAccount(c)
  expect(writes).toEqual([request()])
  expect(calls).toEqual([activate, ...refresh])
  expect(store.activeId).toBe(a.id)
  expect(toast.toasts).toHaveLength(0)
  expect(store.activatingId).toBe(b.id)
  read.resolve(Response.json({ ...selected(b, '2'), name: 'latest' }))
  await first
  expect(store.activatingId).toBeNull()
  expect(store.activeId).toBe(b.id)
  expect(toast.toasts[0]).toMatchObject({ type: 'success', message: '已成功激活账号: latest' })
  api.post = () => Response.json(receipt(c, '2'))
  api.read = () => Response.json(selected(c, '3'))
  await store.activateAccount(c)
  expect(writes).toEqual([request(), request(c, '2')])
  expect(store.activeId).toBe(c.id)
})

test.each(['instance', 'selection', 'selection-error', 'empty', 'list-error'])('no write without a reviewed target and selection: %s', async kind => {
  const { store, toast, writes, api } = await setup()
  const unavailable = () => Response.json({}, { status: 503 })
  if (kind === 'list-error') api.list = unavailable
  if (kind === 'selection-error') api.read = unavailable
  if (kind === 'empty') api.read = () => Response.json({ detail: '没有活跃账号' }, { status: 404 })
  if (kind === 'selection') api.read = () => Response.json(a)
  await store.fetchAll()
  await store.activateAccount(kind === 'instance' ? { ...b, edit_instance: 'x' } : b)
  expect(writes).toEqual([])
  expect(toast.toasts.at(-1)?.type).toBe('error')
  expect(store.activatingId).toBeNull()
})

test.each([
  ['replaced', () => Response.json({ code: 'account_activation_conflict', detail: '账号已变化' }, { status: 409 }), '账号已变化'],
  ['unsupported', () => Response.json({}, { status: 405 }), '升级服务'],
  ['not found', () => Response.json({}, { status: 404 }), '升级服务'],
  ['status', () => Response.json(receipt(), { status: 202 }), '未能确认'],
  ['empty', () => new Response(''), '未能确认'],
  ['ok', () => Response.json({ ...receipt(), ok: false }), '未能确认'],
  ['id', () => Response.json({ ...receipt(), id: 'c' }), '未能确认'],
  ['instance', () => Response.json({ ...receipt(), edit_instance: c.edit_instance }), '未能确认'],
  ['revision', () => Response.json(receipt(b, '3')), '未能确认'],
  ['lost', () => Promise.reject(new Error('lost')), '未能确认'],
] as const)('nonmatching activation receipt: %s, read again without replay or legacy fallback', async (_, response, message) => {
  const { store, toast, calls, writes, api } = await setup()
  api.post = response
  api.read = () => Response.json(selected(c, '2'))
  await store.activateAccount(b)
  expect(calls).toEqual([activate, ...refresh])
  expect(writes).toEqual([request()])
  expect(store.activeId).toBe(c.id)
  expect(toast.toasts).toHaveLength(1)
  expect(toast.toasts[0]?.type).toBe('error')
  expect(toast.toasts[0]?.message).toContain(message)
})

test.each(['failed', 'stale', 'same-id', 'other', 'missing-version'])('do not announce a switch when reconciliation is %s', async kind => {
  const { store, toast, writes, api } = await setup()
  api.read = () => {
    if (kind === 'failed') return Response.json({}, { status: 503 })
    if (kind === 'missing-version') return Response.json(b)
    if (kind === 'same-id') return Response.json({ ...selected(b, '2'), edit_instance: c.edit_instance })
    if (kind === 'other') return Response.json(selected(c, '3'))
    return Response.json(selected(b))
  }
  await store.activateAccount(b)
  expect(writes).toEqual([request()])
  expect(toast.toasts.map(t => t.type)).toEqual(['warning'])
  if (kind === 'failed') {
    expect(store.activeId).toBe(a.id)
    await store.activateAccount(c)
    expect(writes).toEqual([request()])
  }
})

test('an old login cannot publish a response or release the next login’s pending switch', async () => {
  const { store, toast, calls, writes, api } = await setup()
  const old = Promise.withResolvers<Response>()
  const fresh = Promise.withResolvers<Response>()
  api.post = () => old.promise
  const previous = store.activateAccount(b)
  setToken('another-session')
  store.syncReadSession()
  expect(store.activatingId).toBeNull()
  api.post = () => fresh.promise
  api.read = () => Response.json(selected(a, '2'))
  await store.fetchAll()
  const current = store.activateAccount(c)
  old.resolve(Response.json(receipt()))
  await previous
  expect(store.activatingId).toBe(c.id)
  expect(toast.toasts).toHaveLength(0)
  expect(calls).toEqual([activate, ...refresh, activate])
  api.read = () => Response.json(selected(c, '3'))
  fresh.resolve(Response.json(receipt(c, '2')))
  await current
  expect(store.activatingId).toBeNull()
  expect(writes).toEqual([request(), request(c, '2')])
  expect(store.activeId).toBe(c.id)
})
