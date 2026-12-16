import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { plugin } from 'bun'
import { createPinia, setActivePinia } from 'pinia'
import { effectScope, reactive } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'
import { operationsApi } from '../src/api/operations.ts'
import { useAccountsStore } from '../src/stores/accounts.ts'
import { useToastStore } from '../src/stores/toast.ts'

// Exercise the actual SFC setup/watchers; child views are not needed for these ownership tests.
plugin({ name: 'cookie-import-setup-test', setup(build) {
  build.onResolve({ filter: /\.vue$/ }, ({ importer, path }) =>
    importer.endsWith('/CookieImportModal.vue') ? { path, namespace: 'cookie-import-child' } : undefined)
  build.onLoad({ filter: /.*/, namespace: 'cookie-import-child' }, () => ({ contents: 'export default {}', loader: 'js' }))
  build.onLoad({ filter: /\/CookieImportModal\.vue$/ }, async ({ path }) => {
    const { descriptor } = parse(await Bun.file(path).text(), { filename: path })
    return { contents: compileScript(descriptor, { id: 'cookie-import' }).content, loader: 'ts' }
  })
} })
const { default: Modal } = await import('../src/components/modals/CookieImportModal.vue')

function modal() {
  setActivePinia(createPinia())
  const scope = effectScope()
  const props = reactive({ modelValue: true })
  const emit = mock((_: string, open: boolean) => { props.modelValue = open })
  const d = scope.run(() => Modal.setup(props, { emit, expose() {} }))!
  return { d, props, emit, scope, accounts: useAccountsStore(), toast: useToastStore() }
}
function gate<T>() {
  let resolve!: (value: T) => void, reject!: (err: Error) => void
  const promise = new Promise<T>((a, b) => { resolve = a; reject = b })
  return { promise, resolve, reject }
}
afterEach(() => mock.restore())

test.each(['cookieInput', 'namePrefix', 'singleEmail', 'proxyInput', 'autoProbe'])(
  'a change and explicit restore of %s is still a new text draft', async field => {
    const { d, emit, accounts, scope } = modal()
    const saved = gate<boolean>()
    const save = mock((_: unknown) => saved.promise)
    accounts.importBundle = save
    d.cookieInput.value = '{"accounts":[]}'
    const original = d[field].value
    const input = {
      type: field === 'autoProbe' ? 'checkbox' : 'text',
      checked: original, value: original,
    }
    d.textPanel.value = { querySelectorAll: () => [input] }
    const pending = d.handleSubmit()
    if (field === 'autoProbe') input.checked = false
    else input.value = 'second draft'
    d.onTextInput({ target: input })
    input.checked = input.value = original
    d.onTextInput({ target: input })
    saved.resolve(true)
    await pending
    expect(save.mock.calls).toEqual([[{ content: '{"accounts":[]}' }]])
    expect(d.cookieInput.value).toBe('{"accounts":[]}')
    expect(emit).not.toHaveBeenCalled()
    scope.stop()
  },
)

test('focus or same-value input is not a new text draft; an unchanged success still closes', async () => {
  const { d, emit, accounts, scope } = modal()
  const saved = gate<boolean>()
  accounts.importBundle = () => saved.promise
  d.cookieInput.value = '{"accounts":[]}'
  const select = { type: 'select-one', value: 'auto' }
  d.textPanel.value = { querySelectorAll: () => [select] }
  const pending = d.handleSubmit()
  d.onTextInput({ target: select })
  saved.resolve(true)
  await pending
  expect(emit.mock.calls).toEqual([['update:modelValue', false]])
  expect(d.cookieInput.value).toBe('')
  scope.stop()
})

type Report = Awaited<ReturnType<typeof operationsApi.testProxy>>
const report = (name: string): Report => ({ proxy: '', checks: [{ name, ok: true, elapsed_ms: 1 }] })

test.each(['text', 'select-one'])('uncommitted raw proxy %s retires only on an actual change', async type => {
  const { d, scope, toast } = modal()
  const input = { type, value: '' }
  d.proxyPanel.value = { querySelectorAll: () => [input] }
  const first = gate<Report>()
  spyOn(operationsApi, 'testProxy').mockReturnValue(first.promise)
  const pending = d.testProxy()
  d.onTextInput({ target: { value: 'another field' } })
  d.onTextInput({ target: input })
  expect(d.testing.value).toBe(true)
  input.value = type === 'text' ? '正在输入' : 'socks5'
  d.onTextInput({ target: input })
  input.value = ''
  d.onTextInput({ target: input })
  expect([d.proxyInput.value, d.testing.value]).toEqual(['', false])
  first.resolve(report('old'))
  await pending
  expect([d.checks.value, toast.toasts]).toEqual([[], []])
  scope.stop()
})

test.each(['address', 'tabs', 'reopen', 'unmount'])('ignore late diagnostic errors after %s', async mode => {
  const { d, props, scope, toast } = modal()
  const first = gate<Report>()
  const check = spyOn(operationsApi, 'testProxy').mockReturnValue(first.promise)
  const pending = d.testProxy()
  if (mode === 'address') { d.proxyInput.value = 'new.invalid:80'; d.proxyInput.value = '' }
  if (mode === 'tabs') { d.switchTab('file'); d.switchTab('text') }
  if (mode === 'reopen') { props.modelValue = false; props.modelValue = true }
  if (mode === 'unmount') scope.stop()
  first.reject(new Error('old report'))
  await pending
  expect(check.mock.calls.map(([body]) => body)).toEqual([{}])
  expect(check.mock.calls[0][1]?.aborted).toBe(true)
  expect(d.checks.value).toEqual([])
  expect(toast.toasts).toEqual([])
  scope.stop()
})

test.each([true, false])('only the current diagnostic publishes or unlocks (old first: %p)', async oldFirst => {
  const { d, scope, toast } = modal()
  const old = gate<Report>(), current = gate<Report>()
  const check = spyOn(operationsApi, 'testProxy').mockReturnValueOnce(old.promise).mockReturnValueOnce(current.promise)
  const first = d.testProxy()
  d.proxyInput.value = 'new.invalid:80'
  const next = d.testProxy()
  if (oldFirst) {
    old.resolve(report('old')); await first
    expect([d.testing.value, d.checks.value, toast.toasts]).toEqual([true, [], []])
  }
  current.resolve(report('current')); await next
  if (!oldFirst) { old.resolve(report('old')); await first }
  expect(check.mock.calls.map(([body]) => body)).toEqual([{}, { proxy_url: 'new.invalid:80' }])
  expect(check.mock.calls.map(([, signal]) => signal?.aborted)).toEqual([true, false])
  expect(d.checks.value).toEqual(report('current').checks)
  expect(d.testing.value).toBe(false)
  expect(toast.toasts.map(t => t.type)).toEqual(['success'])
  d.namePrefix.value = 'unrelated to the proxy'
  expect(d.checks.value).toEqual(report('current').checks)
  d.proxyInput.value = ''
  expect(d.checks.value).toEqual([])
  scope.stop()
})

test('an empty diagnostic is not an all-pass receipt in the import modal', async () => {
  const { d, scope, toast } = modal()
  spyOn(operationsApi, 'testProxy').mockResolvedValue({ proxy: '', checks: [] })
  await d.testProxy()
  expect([d.testing.value, d.checks.value, toast.toasts.map(t => t.message)])
    .toEqual([false, [], ['诊断结果不完整，请重试']])
  scope.stop()
})
