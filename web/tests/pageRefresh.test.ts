import { expect, test } from 'bun:test'
import { createRenderer } from 'vue'
import { refreshCurrentPage, refreshSuperseded, usePageRefresh } from '../src/composables/usePageRefresh.ts'

const renderer = createRenderer<object, object>({
  createElement: () => ({}), createText: () => ({}), createComment: () => ({}),
  insert() {}, remove() {}, patchProp() {}, setText() {}, setElementText() {},
  parentNode: () => null, nextSibling: () => null,
})

test('global feedback distinguishes abandoned work without changing boolean, void, or rejection semantics', async () => {
  let first: () => Promise<unknown> = async () => undefined
  let second: () => Promise<unknown> = async () => null
  const app = renderer.createApp({ setup() {
    usePageRefresh(() => first())
    usePageRefresh(() => second())
    return () => null
  } })
  expect(await refreshCurrentPage()).toBe(true)
  app.mount({})
  try {
    expect(await refreshCurrentPage()).toBe(true)
    second = async () => false
    expect(await refreshCurrentPage()).toBe(false)
    first = async () => refreshSuperseded
    expect(await refreshCurrentPage()).toBe(refreshSuperseded)
    second = async () => true
    expect(await refreshCurrentPage()).toBe(refreshSuperseded)
    first = async () => { throw Error('unavailable') }
    expect(await refreshCurrentPage()).toBe(false)
  } finally { app.unmount() }
  expect(await refreshCurrentPage()).toBe(true)
})
