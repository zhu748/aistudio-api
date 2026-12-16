import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { createPinia, setActivePinia } from 'pinia'
import { effectScope } from 'vue'
import { accountsApi, type CookieGroupPreview } from '../src/api/accounts.ts'
import { getToken, setToken, setUnauthorizedHandler } from '../src/api/client.ts'
import { useCookieGroupDelete } from '../src/components/accounts/useCookieGroupDelete.ts'
import { systemApi } from '../src/api/system.ts'
import { useToastStore } from '../src/stores/toast.ts'

function gate<T>() {
  let resolve!: (value: T) => void
  let reject!: (err: Error) => void
  const promise = new Promise<T>((a, b) => { resolve = a; reject = b })
  return { promise, resolve, reject }
}
const snapshot = (digit = 'a'): CookieGroupPreview => ({
  revision: digit.repeat(64),
  members: ['A', 'B', 'C'].map((id) => ({ id, name: `Name ${id}` })),
})
function setup() {
  const pinia = createPinia()
  setActivePinia(pinia)
  const scope = effectScope()
  const ui = scope.run(useCookieGroupDelete)!
  const preview = spyOn(accountsApi, 'previewCookieGroup').mockResolvedValue(snapshot())
  const write = spyOn(accountsApi, 'deleteCookieGroup').mockResolvedValue({ deleted: 3 })
  spyOn(accountsApi, 'list').mockResolvedValue([])
  spyOn(accountsApi, 'listGroups').mockResolvedValue([])
  spyOn(accountsApi, 'getActive').mockResolvedValue(null)
  spyOn(systemApi, 'getRotation').mockResolvedValue({ enabled: true, mode: '', accounts: {} })
  const errors = () => useToastStore(pinia).toasts.filter((item) => item.type === 'error')
  return { ...ui, scope, preview, write, errors }
}
afterEach(() => mock.restore())

for (const late of ['success', 'failure'] as const) {
  test(`cancel then reopen same target: ignore late ${late} and double submit`, async () => {
    const ui = setup()
    const old = gate<CookieGroupPreview>()
    ui.preview.mockReturnValueOnce(old.promise)
    const first = ui.previewGroupDelete('inside')
    await ui.previewGroupDelete('inside')
    await ui.confirmGroupDelete()
    expect(ui.preview).toHaveBeenCalledTimes(1)
    ui.cancelGroupDelete()
    await ui.confirmGroupDelete()
    expect(ui.write).not.toHaveBeenCalled()
    await ui.previewGroupDelete('inside')
    if (late === 'success') old.resolve(snapshot('b'))
    else old.reject(new Error('stale failed read'))
    await first
    expect(ui.groupDelete.value?.preview).toEqual(snapshot())
    expect(ui.errors()).toHaveLength(0)
    const pending = gate<{ deleted: number }>()
    ui.write.mockReturnValueOnce(pending.promise)
    const confirmed = ui.confirmGroupDelete()
    await ui.confirmGroupDelete()
    await ui.previewGroupDelete('other')
    expect(ui.groupDelete.value).toBeNull()
    expect(ui.preview).toHaveBeenCalledTimes(2)
    expect(ui.write.mock.calls).toEqual([['inside', snapshot().revision]])
    pending.resolve({ deleted: 3 })
    await confirmed
    await ui.previewGroupDelete('other')
    expect(ui.groupDelete.value?.id).toBe('other')
    ui.scope.stop()
  })
}

for (const id of ['inside', 'other']) {
  test(`closing aborts only the dismissed GET; a late 401 cannot retire the new ${id} read`, async () => {
    const ui = setup()
    ui.preview.mockRestore() // Use the real request path, including the 401 handler.
    const old = gate<Response>(), current = gate<Response>()
    const fetch = spyOn(globalThis, 'fetch').mockReturnValueOnce(old.promise).mockReturnValueOnce(current.promise)
    const unauthorized = mock(() => {})
    setUnauthorizedHandler(unauthorized)
    try {
      const first = ui.previewGroupDelete('inside')
      ui.cancelGroupDelete()
      const stopped = fetch.mock.calls[0]![1]?.signal?.aborted
      const next = ui.previewGroupDelete(id)
      old.resolve(new Response(null, { status: 401 }))
      await first
      const pending = ui.groupDelete.value
      current.resolve(Response.json({ ...snapshot(), profiles_checked: true }))
      await next
      expect(unauthorized).not.toHaveBeenCalled()
      expect(stopped).toBe(true)
      expect(fetch.mock.calls.map(([url, init]) => [init?.method ?? 'GET', url, init?.signal?.aborted])).toEqual([
        ['GET', '/api/accounts/group/inside/members', true],
        ['GET', `/api/accounts/group/${id}/members`, false],
      ])
      expect(pending?.id).toBe(id)
      expect(pending?.preview).toBeUndefined()
      expect(ui.groupDelete.value?.preview?.members).toEqual(snapshot().members)
      expect(ui.errors()).toHaveLength(0)
      expect(ui.write).not.toHaveBeenCalled()
    } finally {
      setUnauthorizedHandler(null)
      ui.scope.stop()
    }
  })
}

test('a late body cannot detach the next read from its cancel button', async () => {
  const ui = setup()
  ui.preview.mockRestore()
  const body = gate<string>(), reading = gate<void>(), next = gate<Response>()
  const response = new Response()
  spyOn(response, 'text').mockImplementation(() => { reading.resolve(); return body.promise })
  const fetch = spyOn(globalThis, 'fetch').mockResolvedValueOnce(response).mockReturnValueOnce(next.promise)
  try {
    const first = ui.previewGroupDelete('inside')
    await reading.promise
    ui.cancelGroupDelete()
    const second = ui.previewGroupDelete('inside')
    body.resolve(JSON.stringify({ ...snapshot(), profiles_checked: true }))
    await first
    expect(ui.groupDelete.value?.preview).toBeUndefined()
    ui.cancelGroupDelete()
    next.resolve(Response.json({ detail: 'late failure' }, { status: 503 }))
    await second
    expect(fetch.mock.calls.map(([, init]) => init?.signal?.aborted)).toEqual([true, true])
    expect(ui.groupDelete.value).toBeNull()
    expect(ui.errors()).toHaveLength(0)
    expect(ui.write).not.toHaveBeenCalled()
  } finally { ui.scope.stop() }
})

for (const fault of ['read fails', 'empty members', 'missing revision']) {
  test(`${fault}: no fallback to cached table or unconditional DELETE`, async () => {
    const ui = setup()
    if (fault === 'read fails') ui.preview.mockRejectedValueOnce(new Error('preview unavailable'))
    else ui.preview.mockResolvedValueOnce(fault === 'empty members'
      ? { ...snapshot(), members: [] } : { ...snapshot(), revision: '' })
    await ui.previewGroupDelete('inside')
    expect(ui.groupDelete.value).toBeNull()
    await ui.confirmGroupDelete()
    expect(ui.errors()).toHaveLength(1)
    expect(ui.write).not.toHaveBeenCalled()
    ui.scope.stop()
  })
}

const malformedPreviews: [string, unknown][] = [
  ['null response', null],
  ['array revision coercible to hex', { ...snapshot(), revision: [snapshot().revision] }],
  ['non-array member list', { ...snapshot(), members: { 0: snapshot().members[0], length: 1 } }],
  ['missing member fields', { ...snapshot(), members: [{}] }],
  ['null member', { ...snapshot(), members: [null] }],
  ['blank member ID', { ...snapshot(), members: [{ id: ' ', name: 'Blank id' }] }],
  ['numeric member ID', { ...snapshot(), members: [{ id: 1, name: 'Numeric id' }] }],
  ['non-string member name', { ...snapshot(), members: [{ id: 'A', name: false }] }],
  ['duplicate member IDs', { ...snapshot(), members: [{ id: 'A', name: 'One' }, { id: 'A', name: 'Two' }] }],
  ['an invalid member among valid members', { ...snapshot(), members: [...snapshot().members, {}] }],
]
for (const [label, body] of malformedPreviews) {
  test(`${label}: a successful but malformed preview cannot authorize deletion`, async () => {
    const ui = setup()
    ui.preview.mockResolvedValueOnce(body)
    await ui.previewGroupDelete('inside')
    const offered = ui.groupDelete.value?.preview !== undefined
    await ui.confirmGroupDelete()
    expect(ui.write).not.toHaveBeenCalled()
    expect(offered).toBe(false)
    expect(ui.groupDelete.value).toBeNull()
    expect(ui.errors().map((item) => item.message)).toEqual(['无法核对凭据组成员，未执行删除'])
    ui.scope.stop()
  })
}

test('unchanged member identity and a legacy empty display name are accepted', async () => {
  const ui = setup()
  const sample = { ...snapshot(), members: [{ id: 'Old.Id@Example', name: '' }] }
  ui.preview.mockResolvedValueOnce(sample)
  ui.write.mockResolvedValueOnce({ deleted: 1 })
  await ui.previewGroupDelete('inside')
  expect(ui.groupDelete.value?.preview).toEqual(sample)
  await ui.confirmGroupDelete()
  expect(ui.write.mock.calls).toEqual([['inside', sample.revision]])
  expect(ui.errors()).toHaveLength(0)
  ui.scope.stop()
})

test('navigating away while the preview is pending cannot reopen or authorize a deletion', async () => {
  const ui = setup()
  const read = gate<CookieGroupPreview>()
  ui.preview.mockReturnValueOnce(read.promise)
  const p = ui.previewGroupDelete('inside')
  ui.scope.stop()
  const stopped = ui.preview.mock.calls[0]![1]?.aborted
  read.resolve(snapshot())
  await p
  await ui.previewGroupDelete('other')
  expect(stopped).toBe(true)
  expect(ui.preview).toHaveBeenCalledTimes(1)
  expect(ui.groupDelete.value).toBeNull()
  await ui.confirmGroupDelete()
  expect(ui.write).not.toHaveBeenCalled()
})

// Exercise the real transport normalization used by the app's /api/accounts/active.
test('only the backend’s specific no-active 404 clears the active account', async () => {
  const storage = Object.getOwnPropertyDescriptor(globalThis, 'sessionStorage')
  if (!storage) Object.defineProperty(globalThis, 'sessionStorage', { configurable: true, value: { getItem: () => null } })
  const response = (status: number, message: string) => new Response(JSON.stringify({ error: { code: status, message } }), { status })
  const fetch = spyOn(globalThis, 'fetch')
  try {
    fetch.mockResolvedValueOnce(response(404, '没有活跃账号'))
    expect(await accountsApi.getActive()).toBeNull()
    for (const [status, message] of [[404, 'Not Found'], [503, '临时不可用']] as const) {
      fetch.mockResolvedValueOnce(response(status, message))
      await expect(accountsApi.getActive()).rejects.toMatchObject({ status, message })
    }
  } finally {
    if (!storage) Reflect.deleteProperty(globalThis, 'sessionStorage')
  }
})

test.each(['reading', 'confirming'])('session replacement while %s invalidates a group confirmation', async when => {
  const token = getToken()
  const ui = setup()
  try {
    const read = ui.previewGroupDelete('inside')
    if (when === 'confirming') await read
    setToken('new-session')
    await read
    await ui.confirmGroupDelete()
    expect(ui.write).not.toHaveBeenCalled()
    expect(ui.groupDelete.value).toBeNull()
  } finally {
    ui.scope.stop()
    setToken(token)
  }
})

test('a preview from an old service cannot authorize a group deletion', async () => {
  const fetch = spyOn(globalThis, 'fetch').mockResolvedValueOnce(Response.json(snapshot()))
  await expect(accountsApi.previewCookieGroup('inside')).rejects.toThrow('升级服务')
  expect(fetch).toHaveBeenCalledTimes(1)
})

test('a successful group receipt must refer to the same revision', async () => {
  const fetch = spyOn(globalThis, 'fetch').mockResolvedValueOnce(Response.json({ revision: snapshot('b').revision, deleted: 3 }))
  await expect(accountsApi.deleteCookieGroup('inside', snapshot().revision)).rejects.toThrow('回执')
  expect(fetch).toHaveBeenCalledTimes(1)
})

test('a mismatched group count requires a fresh list, not a success toast or retry', async () => {
  const ui = setup()
  ui.write.mockResolvedValueOnce({ deleted: 1 })
  await ui.previewGroupDelete('inside')
  await ui.confirmGroupDelete()
  expect(ui.write).toHaveBeenCalledTimes(1)
  expect(accountsApi.list).toHaveBeenCalledTimes(1)
  expect(accountsApi.listGroups).toHaveBeenCalledTimes(1)
  expect(ui.errors().map(t => t.message)).toEqual(['未能确认删除结果，请核对最新账号列表。'])
  ui.scope.stop()
})
