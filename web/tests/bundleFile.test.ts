import { afterEach, beforeEach, expect, test } from 'bun:test'
import { useBundleFile } from '../src/components/modals/useBundleFile.ts'

// 保留已排队的回调，即使 abort 后仍可乱序投递；复用同一 File 对象模拟重选。
const readers: ControlledReader[] = []
class ControlledReader {
  onload?: (e: { target: { result: string } }) => void
  onerror?: () => void
  onabort?: () => void
  aborted = false
  readAsText(file: File) {
    readers.push(this)
    if (file.name === 'unreadable') throw new Error('read failed')
  }
  load(text: string) { this.onload?.({ target: { result: text } }) }
  abort() { this.aborted = true; this.onabort?.() }
}
const original = Object.getOwnPropertyDescriptor(globalThis, 'FileReader')
beforeEach(() => {
  readers.length = 0
  Object.defineProperty(globalThis, 'FileReader', { value: ControlledReader, configurable: true })
})
afterEach(() => {
  if (original) Object.defineProperty(globalThis, 'FileReader', original)
  else Reflect.deleteProperty(globalThis, 'FileReader')
})
const file = (name = 'bundle.json') => new File(['placeholder'], name)

test('a pending replacement immediately revokes the old content and count, never falling back to a server path', () => {
  const d = useBundleFile()
  d.localFilePath.value = '  data/server.json '
  expect(d.filePayload.value).toEqual({ file_path: 'data/server.json' })
  d.selectFile(file('A.json'))
  readers[0].load('[1,2]')
  expect(d.selectedFile.value).toMatchObject({ status: 'ready', count: 2 })
  expect(d.filePayload.value).toEqual({ content: '[1,2]' })
  d.selectFile(file('B.json'))
  expect(d.selectedFile.value).toMatchObject({ name: 'B.json', status: 'reading' })
  expect(d.filePayload.value).toBeNull()
  readers[1].onerror!()
  expect(d.selectedFile.value).toMatchObject({ name: 'B.json', status: 'failed' })
  readers[0].load('[1,2]')
  readers[1].load('[3]')
  expect(d.filePayload.value).toBeNull()
  d.clearSelectedFile()
  expect(d.selectedFile.value).toBeNull()
  expect(d.filePayload.value).toEqual({ file_path: 'data/server.json' })
})

test('same-file retry owns its read; late success, error and abort cannot touch the new draft', () => {
  const d = useBundleFile(), same = file()
  d.selectFile(same)
  d.selectFile(same)
  expect(readers[0].aborted).toBe(true)
  readers[0].load('["stale"]')
  readers[0].onerror!()
  expect(d.filePayload.value).toBeNull()
  readers[1].load('  {"profiles":[1,2,3]} \n')
  readers[0].onabort!()
  readers[0].load('["stale"]')
  expect(d.filePayload.value).toEqual({ content: '{"profiles":[1,2,3]}' })
  expect(d.selectedFile.value).toMatchObject({ status: 'ready', count: 3 })
})

test('clear and empty selection retire pending callbacks, even when fired after a fresh selection', () => {
  const d = useBundleFile()
  d.selectFile(file())
  d.selectFile()
  readers[0].load('["old"]')
  expect([d.selectedFile.value, d.filePayload.value]).toEqual([null, null])
  d.selectFile(file())
  readers[0].onerror!()
  expect(d.selectedFile.value?.status).toBe('reading')
  d.clearSelectedFile()
  readers[1].load('["new"]')
  expect(readers.map(r => r.aborted)).toEqual([true, true])
  expect(d.filePayload.value).toBeNull()
})

test('empty, whitespace, abort and read errors stay selected, cannot submit and permit retry', () => {
  for (const fail of ['empty', 'whitespace', 'abort', 'error', 'throw']) {
    const d = useBundleFile()
    const source = file(fail === 'throw' ? 'unreadable' : 'input.json')
    d.localFilePath.value = 'data/unused.json'
    d.selectFile(source)
    const r = readers.at(-1)!
    if (fail === 'empty' || fail === 'whitespace') r.load(fail === 'empty' ? '' : '   \r\n')
    else if (fail === 'abort') r.onabort!()
    else if (fail === 'error') r.onerror!()
    expect(d.selectedFile.value).toMatchObject({ status: 'failed', name: source.name })
    expect(d.filePayload.value).toBeNull()
    d.selectFile(fail === 'throw' ? file() : source)
    readers.at(-1)!.load('{"accounts":[1]}')
    expect(d.filePayload.value).toEqual({ content: '{"accounts":[1]}' })
  }
})

test('nonempty content, including invalid JSON, reaches the server alone; preview is advisory', () => {
  const d = useBundleFile()
  d.localFilePath.value = 'data/unused.json'
  const cases = [
    ['[1,2]', 2], ['{"cookies":[]}', 1], ['{"accounts":[1,2,3]}', 3],
    ['{"profiles":[1]}', 1], ['{}', 0], ['{"accounts":1}', 1], ['null', null], ['not JSON', null],
  ] as const
  for (const [content, count] of cases) {
    d.selectFile(file())
    readers.at(-1)!.load(' ' + content + ' ')
    expect(d.filePayload.value).toEqual({ content })
    expect(d.selectedFile.value).toMatchObject({ status: 'ready', count })
  }
})

test('browser Cookie exports preview as one account, retaining the original upload and draft ownership', () => {
  const d = useBundleFile()
  for (const n of [1, 2, 4]) {
    const rows = Array.from({ length: n }, (_, i) => ({ name: `cookie${i}`, value: `blå=${i};濃`, domain: '.example.invalid' }))
    const raw = JSON.stringify(rows, null, 2)
    d.selectFile(file('cookies.json'))
    readers.at(-1)!.load(raw)
    expect(d.selectedFile.value).toMatchObject({ status: 'ready', count: 1 })
    expect(d.filePayload.value).toEqual({ content: raw })
  }
  const cookie = { name: 'one', value: 'blue' }, account = { name: 'Two', cookies: 'shade=grey' }
  for (const [data, count] of [
    [[account, account], 2], [{ profiles: [account, account] }, 2], [[], 0],
    [[cookie, account], null], [[account, cookie], null], [[cookie, { name: 'incomplete' }], null],
  ] as const) {
    d.selectFile(file('next.json'))
    readers.at(-1)!.load(JSON.stringify(data))
    expect(d.selectedFile.value).toMatchObject({ status: 'ready', count })
    expect(d.filePayload.value).toEqual({ content: JSON.stringify(data) })
  }
})
