import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { createPinia, setActivePinia, type Pinia } from 'pinia'
import { effectScope, reactive } from 'vue'
import { accountsApi } from '../src/api/accounts.ts'
import { getToken, setToken } from '../src/api/client.ts'
import { operationsApi, type ProxyCheck } from '../src/api/operations.ts'
import { systemApi } from '../src/api/system.ts'
import { useAccountEdit } from '../src/components/modals/useAccountEdit.ts'
import { useAccountsStore } from '../src/stores/accounts.ts'
import { useSystemStore } from '../src/stores/system.ts'
import { useToastStore } from '../src/stores/toast.ts'
import type { Account } from '../src/types/accounts.ts'

const row = (id: string): Account => ({
  id, name: id + ' name', notes: id + ' notes', enabled: true, group: '', email: null,
  auth_user: '0', created_at: '', proxy_url: null,
})
function gate<T>() {
  let resolve!: (value: T) => void
  let reject!: (err: Error) => void
  const promise = new Promise<T>((a, b) => { resolve = a; reject = b })
  return { promise, resolve, reject }
}
function setup() {
  const pinia = createPinia()
  const store = useAccountsStore(pinia)
  const db = { A: row('A'), B: row('B') }
  const snapshots = () => Object.values(db).map(a => ({ ...a }))
  store.accounts = snapshots()
  const update = (id: string, patch: Partial<Account>) => ({
    ...Object.assign(db[id as keyof typeof db], patch),
  })
  const lists = spyOn(accountsApi, 'list').mockImplementation(async () => snapshots())
  spyOn(accountsApi, 'getActive').mockImplementation(async () => ({ ...db.A }))
  const rotation = spyOn(systemApi, 'getRotation').mockResolvedValue({ enabled: true, mode: '', accounts: {} })
  const writes = {
    name: spyOn(accountsApi, 'update').mockImplementation(async (id, name) => update(id, { name })),
    notes: spyOn(accountsApi, 'updateNotes').mockImplementation(async (id, notes) => update(id, { notes })),
    proxy: spyOn(accountsApi, 'updateProxy').mockImplementation(async (id, proxy_url) => update(id, { proxy_url })),
  }
  spyOn(console, 'warn').mockImplementation(() => {})
  return { pinia, store, db, update, lists, rotation, writes }
}
function editor(pinia: Pinia, account: Account) {
  setActivePinia(pinia)
  const props = reactive({ modelValue: true, account })
  const scope = effectScope()
  const close = mock(() => { props.modelValue = false })
  const api = scope.run(() => useAccountEdit(props, close))!
  const reopen = (next = account) => {
    props.modelValue = false
    props.account = next
    props.modelValue = true
  }
  return { ...api, props, close, reopen, stop: () => scope.stop() }
}
afterEach(() => mock.restore())

test('save only the clicked account and submitted fields across awaits; another account may save concurrently', async () => {
  const { pinia, db, update, writes } = setup()
  const d = editor(pinia, { ...db.A })
  const receipt = gate<Account>()
  writes.proxy.mockImplementationOnce((id, proxy_url) => { update(id, { proxy_url }); return receipt.promise })
  d.inputProxy.value = 'http://example.test:3128'
  d.inputNotes.value = 'A submitted notes'
  d.inputName.value = '  A submitted name  '
  const saving = d.handleSave()
  d.reopen({ ...db.B })
  expect(d.saving.value).toBe(false)
  expect(d.inputProxy.value).toBe('')
  d.inputName.value = 'B new name'
  await d.handleSave()
  expect(writes.notes).not.toHaveBeenCalled()
  expect(writes.name.mock.calls).toEqual([['B', 'B new name']])
  d.reopen({ ...db.B })
  d.inputNotes.value = 'B unsaved notes'
  receipt.resolve({ ...db.A })
  await saving
  expect(writes.name.mock.calls).toEqual([['B', 'B new name'], ['A', 'A submitted name']])
  expect(writes.notes.mock.calls).toEqual([['A', 'A submitted notes']])
  expect(writes.proxy.mock.calls).toEqual([['A', 'http://example.test:3128']])
  expect([d.close.mock.calls.length, d.props.modelValue, d.inputNotes.value]).toEqual([1, true, 'B unsaved notes'])
})

test('same-id lock spans remounts in one Pinia, releases on failure, and never queues clicks or locks another Pinia', async () => {
  const { pinia, db, writes } = setup()
  const first = editor(pinia, { ...db.A })
  const blocked = gate<Account>()
  writes.name.mockReturnValueOnce(blocked.promise)
  first.inputName.value = 'first'
  const save = first.handleSave()
  first.stop()
  const next = editor(pinia, { ...db.A })
  next.inputName.value = 'second'
  expect(next.saving.value).toBe(true)
  await next.handleSave()
  const otherPinia = createPinia()
  useAccountsStore(otherPinia).accounts = [{ ...db.A }]
  const other = editor(otherPinia, { ...db.A })
  expect(other.saving.value).toBe(false)
  other.inputName.value = 'another instance'
  await other.handleSave()
  blocked.reject(new Error('PUT failed'))
  await save
  expect(first.close).not.toHaveBeenCalled()
  expect(next.saving.value).toBe(false)
  expect(next.props.modelValue).toBe(true)
  expect(writes.name.mock.calls).toEqual([['A', 'first'], ['A', 'another instance']])
  await next.handleSave()
  expect(writes.name.mock.calls.at(-1)).toEqual(['A', 'second'])
})

for (const field of ['name', 'notes'] as const) {
  const input = field === 'name' ? 'inputName' : 'inputNotes'
  const sibling = field === 'name' ? 'notes' : 'name'
  const otherInput = field === 'name' ? 'inputNotes' : 'inputName'

  test(field + ': a stale list cannot swallow an explicit restore; receipts never populate form or unrelated fields', async () => {
    const { pinia, db, store, lists, update, writes } = setup()
    const original = { ...db.A }
    const d = editor(pinia, original)
    lists.mockRejectedValue(new Error('list unavailable'))
    // An Account receipt contains all metadata; only the written field is evidence.
    writes[field].mockImplementationOnce(async (id, v) => ({
      ...update(id, { [field]: v }), [sibling]: 'unrelated receipt value',
    }))
    d[input].value = 'R'
    await d.handleSave()
    expect(db.A[field]).toBe('R')
    expect(store.accounts[0]).toEqual(original)
    d.reopen()
    expect(d[input].value).toBe(original[field]!)
    d[otherInput].value = original[sibling]!
    await d.handleSave()
    expect(writes[sibling]).not.toHaveBeenCalled()
    d.reopen()
    d[input].value = original[field]!
    await d.handleSave()
    expect(db.A[field]).toBe(original[field]!)
    expect(writes[field].mock.calls).toEqual([['A', 'R'], ['A', original[field]!]])
    d.reopen()
    d[input].value = original[field]!
    await d.handleSave() // Now both the list and latest same-field receipt agree.
    expect(writes[field]).toHaveBeenCalledTimes(2)
  })

  test(field + ': a late ACK R cannot replace an independently accepted list E or suppress an explicit E→R', async () => {
    const { pinia, db, store, lists, writes } = setup()
    const receipt = gate<Account>()
    writes[field].mockImplementationOnce((_id, v) => { db.A[field] = v; return receipt.promise })
    const d = editor(pinia, { ...db.A })
    d[input].value = 'R'
    const first = d.handleSave()
    const ack = { ...db.A }
    expect(ack[field]).toBe('R')
    db.A[field] = 'E'
    await store.fetchAll()
    const staleProp = { ...db.A, [field]: 'stale rotation copy' }
    d.reopen(staleProp)
    expect(d[input].value).toBe('E')
    lists.mockRejectedValue(new Error('post-ACK list failed'))
    receipt.resolve(ack)
    await first
    expect(d.close).not.toHaveBeenCalled()
    expect([store.accountRows[0]![field], d[input].value]).toEqual(['E', 'E'])
    d[input].value = 'R'
    await d.handleSave()
    expect(writes[field].mock.calls).toEqual([['A', 'R'], ['A', 'R']])
    expect(writes[sibling]).not.toHaveBeenCalled()
    expect(db.A[field]).toBe('R')
  })
}

test('retire hints only on an accepted accounts list begun after ACK, not on rotation, superseded lists or failures', async () => {
  const { pinia, store, db, lists, rotation, writes } = setup()
  const saved = { ...db.A }
  lists.mockRejectedValue(new Error('GET list failed'))
  await store.saveAccountEdits('A', { name: 'R' })
  const older = gate<Account[]>()
  lists.mockReturnValueOnce(older.promise)
  const superseded = store.fetchAll()
  await store.fetchAll() // newer failure, no authoritative list
  older.resolve([saved])
  await superseded
  await useSystemStore(pinia).fetchRotation()
  expect(await store.saveAccountEdits('A', { name: saved.name })).toBe(true)
  expect(writes.name.mock.calls).toEqual([['A', 'R'], ['A', saved.name]])
  await store.saveAccountEdits('A', { name: 'another R' })
  db.A.name = saved.name // External write (ABA), not reflected by the receipt.
  lists.mockResolvedValueOnce([{ ...db.A }])
  rotation.mockRejectedValueOnce(new Error('rotation failed'))
  expect(await store.fetchAll()).toBe(false) // The accounts GET itself still succeeded.
  await store.saveAccountEdits('A', { name: saved.name })
  expect(writes.name).toHaveBeenCalledTimes(3)
})

test('stale rotation/display and an unchanged open form do not rewrite fields on later saves', async () => {
  const { pinia, store, db, rotation, writes } = setup()
  rotation.mockResolvedValue({
    enabled: true, mode: '', accounts: {
      A: { name: 'stale', notes: 'stale', requests: 17, success: 0, rate_limited: 0, errors: 0 },
    },
  })
  await store.fetchAll()
  const snapshot = store.accountRows[0]!
  expect([snapshot.name, snapshot.notes, snapshot.requests]).toEqual([db.A.name, db.A.notes, 17])
  const d = editor(pinia, snapshot)
  db.A.name = 'new name'
  db.A.notes = 'new notes'
  await store.fetchAll()
  d.props.account = store.accountRows[0]! // render with the same id must not reset an open draft
  d.inputProxy.value = 'http://example.test:3128'
  await d.handleSave()
  expect(writes.proxy.mock.calls).toEqual([['A', 'http://example.test:3128']])
  expect(writes.name).not.toHaveBeenCalled()
  expect(writes.notes).not.toHaveBeenCalled()
  expect(store.accountRows[0]!.proxy_url).toBe('http://example.test:3128')
  d.reopen(snapshot)
  expect([d.inputName.value, d.inputNotes.value, d.inputProxy.value]).toEqual([db.A.name, db.A.notes, db.A.proxy_url])
  await d.handleSave()
  expect(writes.proxy).toHaveBeenCalledTimes(1)
  d.reopen()
  d.inputProxy.value = ''
  d.inputName.value = '  '
  await d.handleSave()
  expect(d.props.modelValue).toBe(true)
  expect(writes.proxy).toHaveBeenCalledTimes(1)
  d.inputName.value = db.A.name
  d.inputNotes.value = '' // Empty notes means clear, not missing.
  await d.handleSave()
  expect(writes.proxy.mock.calls.at(-1)).toEqual(['A', null])
  expect(writes.name).not.toHaveBeenCalled()
  expect(writes.notes.mock.calls).toEqual([['A', '']])
  expect(store.accountRows[0]!.proxy_url).toBeNull()
})

test('a same-open edit during save stays editable; failed/partial saves remain retryable without unrelated PUTs', async () => {
  const { pinia, db, update, writes } = setup()
  const d = editor(pinia, { ...db.A })
  const wait = gate<Account>()
  writes.notes.mockImplementationOnce((id, notes) => { update(id, { notes }); return wait.promise })
  d.inputNotes.value = 'initial submit'
  d.inputName.value = 'frozen'
  const pending = d.handleSave()
  d.inputName.value = 'later'
  wait.resolve({ ...db.A })
  await pending
  expect(db.A.name).toBe('frozen')
  expect(d.inputName.value).toBe('later')
  expect(d.close).not.toHaveBeenCalled()
  writes.name.mockRejectedValueOnce(new Error('unavailable'))
  await d.handleSave()
  expect(d.close).not.toHaveBeenCalled()
  await d.handleSave()
  expect(writes.name.mock.calls).toEqual([['A', 'frozen'], ['A', 'later'], ['A', 'later']])
  expect(writes.notes.mock.calls).toEqual([['A', 'initial submit']])
  expect(d.close).toHaveBeenCalledTimes(1)
})

test('late proxy tests cannot overwrite another editor’s result, spinner or toast (switch, reopen, unmount)', async () => {
  const { pinia, db } = setup()
  const d = editor(pinia, { ...db.A })
  const toast = useToastStore(pinia)
  const check = (name: string, ok: boolean) => ({ proxy: '', checks: [{ name, ok, elapsed_ms: 1 }] })
  type Checks = { proxy: string; checks: ProxyCheck[] }
  const first = gate<Checks>(), second = gate<Checks>(), third = gate<Checks>()
  const api = spyOn(operationsApi, 'testProxy').mockReturnValueOnce(first.promise)
    .mockReturnValueOnce(second.promise).mockReturnValueOnce(third.promise)
  d.inputProxy.value = 'http://example.test:3128'
  const one = d.testProxy()
  d.reopen({ ...db.B })
  const two = d.testProxy()
  first.resolve(check('old', false))
  await one
  expect([d.checks.value, d.testing.value, toast.toasts]).toEqual([[], true, []])
  second.resolve(check('current', true))
  await two
  expect(d.checks.value).toEqual(check('current', true).checks)
  expect(toast.toasts.map(t => t.type)).toEqual(['success'])
  d.reopen({ ...db.B })
  expect(d.checks.value).toEqual([])
  const three = d.testProxy()
  d.stop()
  third.reject(new Error('late test'))
  await three
  expect(toast.toasts.map(t => t.type)).toEqual(['success'])
  expect(api.mock.calls).toEqual([[{ proxy_url: 'http://example.test:3128' }], [{}], [{}]])
})

test('a different account or mismatched response identity is not evidence for the edited field', async () => {
  const { pinia, store, db, lists, writes } = setup()
  lists.mockRejectedValue(new Error('no confirmation'))
  await store.saveAccountEdits('A', { name: 'R' })
  const b = editor(pinia, { ...db.B })
  b.inputName.value = db.B.name
  await b.handleSave()
  expect(writes.name.mock.calls).toEqual([['A', 'R']])
  writes.notes.mockResolvedValueOnce({ ...db.B, notes: 'mismatched receipt' })
  await store.saveAccountEdits('A', { notes: 'not confirmed' })
  const a = editor(pinia, { ...db.A })
  a.inputNotes.value = db.A.notes!
  await a.handleSave()
  expect(writes.notes.mock.calls).toEqual([['A', 'not confirmed']])
})

test('after partial success or an in-flight edit, retry must not replay previously settled fields over newer external values', async () => {
  const { pinia, store, db, update, writes } = setup()
  const d = editor(pinia, { ...db.A })
  const wait = gate<Account>()
  writes.name.mockImplementationOnce((id, name) => { update(id, { name }); return wait.promise })
  d.inputName.value = 'R'
  const first = d.handleSave()
  d.inputNotes.value = 'later note'
  wait.resolve({ ...db.A })
  await first
  db.A.name = 'independent E'
  await store.fetchAll()
  d.inputProxy.value = 'http://example.test:3128'
  writes.notes.mockRejectedValueOnce(new Error('retry later'))
  await d.handleSave()
  expect(d.props.modelValue).toBe(true)
  db.A.proxy_url = 'http://second.example.test:3128'
  await store.fetchAll()
  await d.handleSave()
  expect(writes.name.mock.calls).toEqual([['A', 'R']])
  expect(writes.proxy.mock.calls).toEqual([['A', 'http://example.test:3128']])
  expect(writes.notes.mock.calls).toEqual([['A', 'later note'], ['A', 'later note']])
  expect([db.A.name, db.A.proxy_url]).toEqual(['independent E', 'http://second.example.test:3128'])
})

test('editing the same field again during a save preserves the new intent', async () => {
  const { pinia, store, db, update, writes } = setup()
  const d = editor(pinia, { ...db.A })
  const wait = gate<Account>()
  writes.name.mockImplementationOnce((id, name) => { update(id, { name }); return wait.promise })
  d.inputName.value = 'R'
  const first = d.handleSave()
  d.inputName.value = 'different draft'
  d.inputName.value = 'R'
  wait.resolve({ ...db.A })
  await first
  expect(d.props.modelValue).toBe(true)
  db.A.name = 'independent E'
  await store.fetchAll()
  await d.handleSave()
  expect(writes.name.mock.calls).toEqual([['A', 'R'], ['A', 'R']])
  expect(db.A.name).toBe('R')
})

for (const withSibling of [false, true]) {
  test(`re-entering the submitted proxy during pending save preserves the new intent (notes=${withSibling})`, async () => {
    const { pinia, store, db, update, writes } = setup()
    const d = editor(pinia, { ...db.A })
    const wait = gate<Account>()
    const P = 'http://p.example.test:3128'
    const E = 'http://e.example.test:3128'
    writes.proxy.mockImplementationOnce((id, proxy_url) => { update(id, { proxy_url }); return wait.promise })
    d.inputProxy.value = P
    const first = d.handleSave()
    const oldReceipt = { ...db.A }
    d.inputProxy.value = 'http://temporary.example.test:3128'
    d.inputProxy.value = P
    if (withSibling) d.inputNotes.value = 'later note'
    db.A.proxy_url = E
    await store.fetchAll()
    wait.resolve(oldReceipt)
    await first
    expect(d.props.modelValue).toBe(true)
    expect(db.A.proxy_url).toBe(E)
    await d.handleSave()
    expect(writes.proxy.mock.calls).toEqual([['A', P], ['A', P]])
    expect(db.A.proxy_url).toBe(P)
    expect(writes.notes.mock.calls).toEqual(withSibling ? [['A', 'later note']] : [])
  })
}

test('restoring the trimmed opening mask leaves the proxy untouched and only submits notes', async () => {
  const { pinia, store, db, writes } = setup()
  const mask = 'https://***@masked.invalid:8443'
  db.A.proxy_url = '  ' + mask + '  '
  await store.fetchAll()
  const d = editor(pinia, { ...db.A })
  d.inputProxy.value = 'http://discarded.invalid:8123'
  d.inputProxy.value = mask
  d.inputNotes.value = 'keep this note'
  await d.handleSave()
  expect(writes.proxy.mock.calls).toEqual([])
  expect(writes.notes.mock.calls).toEqual([['A', 'keep this note']])
  expect(db.A.proxy_url).toBe('  ' + mask + '  ')
  expect(d.close).toHaveBeenCalledTimes(1)
})

test.each([
  ['https://***@masked.invalid:8443', 'https://***@masked.invalid:9443'],
  ['http://***@opaque@masked.invalid:8080', 'http://***@opaque@other.invalid:8080'],
  ['socks5h://***@masked.invalid:1080', 'socks5h://chosen:***@other.invalid:1080'],
  ['socks5h://***@masked.invalid:1080', 'socks5h://***:chosen@other.invalid:1080'],
  ['socks5h://***@masked.invalid:1080', 'other.invalid:8080:chosen:***'],
  ['***@bare.invalid:8080', '***@bare.invalid:8181'],
  ['turn://***@t.invalid:3478', 'turn:***@other.invalid:3479'],
  ['turn:legacy.invalid:3478?username=old&password=***', 'turn:legacy.invalid:3479?username=old&password=***'],
  [null, 'https://***@pasted-mask.invalid:8443'],
])('reject a retained or pasted mask before any field writes or test (%j)', async (before, masked) => {
  const { pinia, store, db, writes } = setup()
  db.A.proxy_url = before
  await store.fetchAll()
  const d = editor(pinia, { ...db.A })
  const check = spyOn(operationsApi, 'testProxy').mockResolvedValue({ proxy: '', checks: [] })
  d.inputProxy.value = masked
  d.inputNotes.value = 'not lost'
  d.inputName.value = 'also a draft'
  await d.handleSave()
  expect(d.props.modelValue).toBe(true)
  expect([d.inputProxy.value, d.inputNotes.value, d.inputName.value]).toEqual([masked, 'not lost', 'also a draft'])
  expect(d.proxyError.value).toContain('代理凭据已隐藏')
  expect([writes.proxy.mock.calls, writes.notes.mock.calls, writes.name.mock.calls]).toEqual([[], [], []])
  await d.testProxy()
  expect(check.mock.calls).toEqual([])
  const complete = 'https://new:pa***ss@other.invalid:9443'
  d.inputProxy.value = complete
  expect(d.proxyError.value).toBe('')
  await d.testProxy()
  expect(check.mock.calls).toEqual([[{ proxy_url: complete }]])
  await d.handleSave()
  expect([writes.proxy.mock.calls, writes.notes.mock.calls, writes.name.mock.calls]).toEqual([
    [['A', complete]], [['A', 'not lost']], [['A', 'also a draft']],
  ])
})

test('an unchanged mask is not sent by diagnostics but does not stop a notes-only or explicit clear save', async () => {
  const { pinia, store, db, writes } = setup()
  const original = 'https://***@masked.invalid:8443'
  db.A.proxy_url = original
  await store.fetchAll()
  const d = editor(pinia, { ...db.A })
  const check = spyOn(operationsApi, 'testProxy').mockResolvedValue({ proxy: '', checks: [] })
  await d.testProxy()
  expect(check.mock.calls).toEqual([])
  expect(d.proxyError.value).toContain('清空')
  d.inputNotes.value = 'notes only'
  await d.handleSave()
  expect(writes.proxy.mock.calls).toEqual([])
  expect(writes.notes.mock.calls).toEqual([['A', 'notes only']])
  d.reopen()
  d.inputProxy.value = ''
  await d.testProxy()
  expect(check.mock.calls).toEqual([[{}]])
  await d.handleSave()
  expect(writes.proxy.mock.calls).toEqual([['A', null]])
})

test('an opening mask is not a restorable value after a replacement settles in the same editor', async () => {
  const { pinia, store, db, update, writes } = setup()
  const opening = 'http://***@previous.invalid:8080'
  const replacement = 'http://complete.invalid:8081'
  db.A.proxy_url = opening
  await store.fetchAll()
  const d = editor(pinia, { ...db.A })
  const receipt = gate<Account>()
  writes.proxy.mockImplementationOnce((id, url) => { update(id, { proxy_url: url }); return receipt.promise })
  d.inputProxy.value = replacement
  const pending = d.handleSave()
  d.inputProxy.value = opening
  d.inputNotes.value = 'later note'
  receipt.resolve({ ...db.A })
  await pending
  expect(d.props.modelValue).toBe(true)
  await d.handleSave()
  expect(d.proxyError.value).toContain('代理凭据已隐藏')
  expect([writes.proxy.mock.calls, writes.notes.mock.calls, db.A.proxy_url]).toEqual([
    [['A', replacement]], [], replacement,
  ])
  d.inputProxy.value = ''
  await d.handleSave()
  expect(writes.proxy.mock.calls).toEqual([['A', replacement], ['A', null]])
  expect(writes.notes.mock.calls).toEqual([['A', 'later note']])
})

test('a failed replacement does not retire the opening mask; after restore a note can be saved', async () => {
  const { pinia, store, db, writes } = setup()
  const opening = 'http://***@previous.invalid:8080'
  const attempt = 'http://replacement.invalid:8081'
  db.A.proxy_url = opening
  await store.fetchAll()
  const d = editor(pinia, { ...db.A })
  writes.proxy.mockRejectedValueOnce(new Error('fixture failure'))
  d.inputProxy.value = attempt
  await d.handleSave()
  expect(d.props.modelValue).toBe(true)
  d.inputProxy.value = opening
  d.inputNotes.value = 'note after failure'
  await d.handleSave()
  expect(writes.proxy.mock.calls).toEqual([['A', attempt]])
  expect(writes.notes.mock.calls).toEqual([['A', 'note after failure']])
  expect(db.A.proxy_url).toBe(opening)
})

test('switching owners discards the mask error; preserve real partial asterisks and non-credential stars', async () => {
  const { pinia, store, db, writes } = setup()
  db.A.proxy_url = 'https://***@masked.invalid:8080'
  // An unmasked response with a literal password and a bridge fragment with stars.
  db.B.proxy_url = 'http://known:***@raw.invalid:8080'
  await store.fetchAll()
  const d = editor(pinia, { ...db.A })
  d.inputProxy.value = 'https://***@masked.invalid:8081'
  await d.handleSave()
  expect(d.proxyError.value).not.toBe('')
  d.reopen({ ...db.B })
  expect(d.proxyError.value).toBe('')
  d.inputProxy.value = 'http://known:***@raw.invalid:8081'
  await d.handleSave()
  d.reopen({ ...db.B })
  const literalFragment = 'turn://relay.invalid:3478#password=***'
  d.inputProxy.value = literalFragment
  await d.handleSave()
  expect(writes.proxy.mock.calls).toEqual([['B', 'http://known:***@raw.invalid:8081'], ['B', literalFragment]])
})

test.each(['PUT', 'list'])('a composition started during %s keeps the editor and protects the uncommitted input', async stage => {
  const { pinia, db, writes, lists, update } = setup()
  const d = editor(pinia, { ...db.A })
  const pending = gate<void>(), started = gate<void>()
  const hold = async () => { started.resolve(); await pending.promise }
  if (stage === 'PUT') writes.notes.mockImplementationOnce(async (id, notes) => {
    await hold()
    return update(id, { notes })
  })
  else lists.mockImplementationOnce(async () => { await hold(); return [{ ...db.A }] })
  d.inputNotes.value = 'first'
  const first = d.handleSave()
  await started.promise
  d.startComposition({ target: { value: 'first' } } as CompositionEvent)
  pending.resolve()
  await first
  expect(d.props.modelValue).toBe(true)
  await d.handleSave()
  expect(d.close).not.toHaveBeenCalled()
  expect(writes.notes.mock.calls).toEqual([['A', 'first']])
  d.inputNotes.value = 'first 最新'
  d.endComposition()
  expect(writes.notes).toHaveBeenCalledTimes(1)
  await d.handleSave()
  expect(writes.notes.mock.calls).toEqual([['A', 'first'], ['A', 'first 最新']])
  expect(d.close).toHaveBeenCalledTimes(1)
})

test.each(['name', 'notes'] as const)('cancelling composition does not turn %s into an external-value restore', async field => {
  const { pinia, db, store, writes } = setup()
  if (field === 'notes') db.A.notes = 'line 1\r\nline 2'
  await store.fetchAll()
  const d = editor(pinia, { ...db.A })
  const original = db.A[field]!.replace(/\r\n/g, '\n')
  d.startComposition({ target: { value: original } } as CompositionEvent)
  // v-model emits the DOM value even on cancellation, before the end event bubbles.
  d[field === 'name' ? 'inputName' : 'inputNotes'].value = original
  d.endComposition()
  db.A[field] = 'updated elsewhere'
  await store.fetchAll()
  d[field === 'name' ? 'inputNotes' : 'inputName'].value = 'edit another field'
  await d.handleSave()
  expect(writes[field]).not.toHaveBeenCalled()
  expect(db.A[field]).toBe('updated elsewhere')
  expect(d.close).toHaveBeenCalledTimes(1)
})

test('closing while composing does not lock the next editor or send an unfinished proxy for checking', async () => {
  const { pinia, db, writes } = setup()
  const d = editor(pinia, { ...db.A })
  const check = spyOn(operationsApi, 'testProxy').mockResolvedValue({ proxy: '', checks: [] })
  d.startComposition({ target: { value: '' } } as CompositionEvent)
  await d.testProxy()
  expect(check).not.toHaveBeenCalled()
  d.reopen({ ...db.B })
  d.inputNotes.value = 'B edit'
  await d.handleSave()
  expect(writes.notes.mock.calls).toEqual([['B', 'B edit']])
  expect(d.close).toHaveBeenCalledTimes(1)
})

test('three edits share one trailing refresh, no-ops need none and success messages omit the proxy address', async () => {
  const { pinia, db, lists, rotation, store } = setup()
  const proxy = 'http://example.invalid:3128'
  const edits = { name: 'name', notes: 'notes', proxy_url: proxy }
  const settled: string[] = []
  expect(await store.saveAccountEdits('A', edits, field => settled.push(field))).toBe(true)
  expect(settled).toEqual(['proxy_url', 'notes', 'name'])
  expect(store.accounts[0]).toEqual({ ...db.A, ...edits })
  expect(await store.saveAccountEdits('A', edits)).toBe(true)
  expect([lists.mock.calls.length, rotation.mock.calls.length]).toEqual([1, 1])
  expect(useToastStore(pinia).toasts.some(t => t.message.includes(proxy))).toBe(false)
})

test('partial failure refreshes once before releasing the lock, then retries only the unsettled fields', async () => {
  const { pinia, db, lists, writes } = setup()
  const d = editor(pinia, { ...db.A })
  const final = gate<Account[]>(), fetching = gate<void>()
  lists.mockImplementationOnce(() => { fetching.resolve(); return final.promise })
  d.inputProxy.value = 'http://example.invalid:3128'
  d.inputNotes.value = 'keep notes'
  d.inputName.value = 'keep name'
  writes.notes.mockRejectedValueOnce(new Error('failed'))
  const first = d.handleSave()
  await fetching.promise
  expect(d.saving.value).toBe(true)
  expect(writes.notes).toHaveBeenCalledTimes(1)
  expect(writes.name).not.toHaveBeenCalled()
  final.resolve([{ ...db.A }])
  await first
  expect(d.props.modelValue).toBe(true)
  db.A.proxy_url = null
  await d.handleSave()
  expect([writes.proxy.mock.calls.length, writes.notes.mock.calls.length, writes.name.mock.calls.length]).toEqual([1, 2, 1])
  expect([db.A.proxy_url, db.A.notes, db.A.name]).toEqual([null, 'keep notes', 'keep name'])
  expect(lists).toHaveBeenCalledTimes(2)
})

test.each(['identity', 'value'])('an unexpected %s in a write receipt cannot discard drafts or send more fields', async mismatch => {
  const { pinia, db, lists, writes } = setup()
  const d = editor(pinia, { ...db.A })
  d.inputNotes.value = 'keep'
  d.inputName.value = 'later'
  writes.notes.mockResolvedValueOnce(mismatch === 'identity' ? { ...db.B, notes: 'keep' } : { ...db.A })
  await d.handleSave()
  expect([d.props.modelValue, d.inputNotes.value, d.inputName.value]).toEqual([true, 'keep', 'later'])
  expect(writes.name).not.toHaveBeenCalled()
  expect(lists).toHaveBeenCalledTimes(1)
  await d.handleSave()
  expect(writes.notes).toHaveBeenCalledTimes(2)
  expect(writes.name.mock.calls).toEqual([['A', 'later']])
  expect(d.close).toHaveBeenCalledTimes(1)
})

test('a masked proxy receipt is valid, but a different plain address or an unconfirmed clear is not', async () => {
  const { db, store, writes } = setup()
  const proxy = 'http://example.invalid:8123'
  writes.proxy.mockResolvedValueOnce({ ...db.A, proxy_url: 'http://elsewhere.invalid:8123' })
  expect(await store.saveAccountEdits('A', { proxy_url: proxy })).toBe(false)
  const masked = { ...db.A, proxy_url: 'http://***@example.invalid:8123' }
  writes.proxy.mockResolvedValueOnce(masked)
  expect(await store.saveAccountEdits('A', { proxy_url: 'http://user:fixture@example.invalid:8123' })).toBe(true)
  db.A.proxy_url = masked.proxy_url
  await store.fetchAll()
  writes.proxy.mockResolvedValueOnce(masked)
  expect(await store.saveAccountEdits('A', { proxy_url: null })).toBe(false)
  expect(await store.saveAccountEdits('A', { proxy_url: null })).toBe(true)
})

test('a lost receipt triggers a read; retry after a confirmed write does not replay it', async () => {
  const { pinia, db, writes, lists } = setup()
  const d = editor(pinia, { ...db.A })
  writes.notes.mockImplementationOnce(async (_, notes) => {
    db.A.notes = notes
    throw new Error('response lost')
  })
  d.inputNotes.value = 'already saved'
  d.inputName.value = 'to be saved'
  await d.handleSave()
  expect(d.props.modelValue).toBe(true)
  expect(lists).toHaveBeenCalledTimes(1)
  expect(writes.name).not.toHaveBeenCalled()
  await d.handleSave()
  expect(writes.notes).toHaveBeenCalledTimes(1)
  expect(writes.name).toHaveBeenCalledTimes(1)
  expect(d.close).toHaveBeenCalledTimes(1)
})

test('a login change during the first write stops the remaining writes, toasts and refresh', async () => {
  const { pinia, db, store, writes, lists } = setup()
  const token = getToken()
  const pending = gate<Account>()
  writes.proxy.mockReturnValueOnce(pending.promise)
  const edits = { proxy_url: 'http://example.invalid:8123', notes: 'later' }
  const first = store.saveAccountEdits('A', edits)
  setToken(token)
  store.syncReadSession()
  pending.resolve({ ...db.A, ...edits })
  expect(await first).toBe(false)
  expect(writes.notes).not.toHaveBeenCalled()
  expect(lists).not.toHaveBeenCalled()
  expect(useToastStore(pinia).toasts).toEqual([])
  expect(store.isSavingAccount('A')).toBe(false)
})
