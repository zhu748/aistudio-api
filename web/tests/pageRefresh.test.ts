import { expect, test } from 'bun:test'
import { createRenderer, ref } from 'vue'
import { refreshCurrentPage, refreshSuperseded, usePageRefresh, useRefreshFeedback } from '../src/composables/usePageRefresh.ts'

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

for (const oldFirst of [true, false]) {
  for (const oldOK of [true, false]) {
    test(`revisiting a page gives the new refresh its own feedback (old first: ${oldFirst}, old OK: ${oldOK})`, async () => {
      const route = ref({ name: 'requests', query: '' })
      const old = Promise.withResolvers<boolean>(), next = Promise.withResolvers<boolean>()
      const messages: boolean[] = []
      let calls = 0, bar!: ReturnType<typeof useRefreshFeedback>
      const app = renderer.createApp({ setup() {
        usePageRefresh(() => (++calls === 1 ? old : next).promise)
        bar = useRefreshFeedback(() => route.value.name, ok => messages.push(ok))
        return () => null
      } })
      app.mount({})
      try {
        const first = bar.refresh()
        route.value = { name: 'requests', query: 'request_id=A' }
        await bar.refresh()
        expect([bar.refreshing.value, calls]).toEqual([true, 1])
        route.value = { name: 'settings', query: '' }
        route.value = { name: 'requests', query: '' }
        expect(bar.refreshing.value).toBe(false)
        const second = bar.refresh()
        expect([bar.refreshing.value, calls]).toEqual([true, 2])
        if (oldFirst) {
          old.resolve(oldOK); await first
          expect([bar.refreshing.value, messages]).toEqual([true, []])
        }
        next.resolve(!oldOK); await second
        expect([bar.refreshing.value, messages]).toEqual([false, [!oldOK]])
        if (!oldFirst) { old.resolve(oldOK); await first }
        expect([bar.refreshing.value, messages, calls]).toEqual([false, [!oldOK], 2])
      } finally { app.unmount() }
    })
  }
}

test('removing the layout silences its pending result even without another route', async () => {
  const wait = Promise.withResolvers<boolean>(), reports: boolean[] = []
  let bar!: ReturnType<typeof useRefreshFeedback>
  const app = renderer.createApp({ setup() {
    usePageRefresh(() => wait.promise)
    bar = useRefreshFeedback(() => 'settings', ok => reports.push(ok))
    return () => null
  } })
  app.mount({})
  const result = bar.refresh()
  app.unmount()
  wait.resolve(false); await result
  expect([bar.refreshing.value, reports]).toEqual([false, []])
})

test('one synchronous failure does not skip another pending handler', async () => {
  const wait = Promise.withResolvers<boolean>(), reports: boolean[] = []
  let bar!: ReturnType<typeof useRefreshFeedback>, calls = 0
  const app = renderer.createApp({ setup() {
    usePageRefresh(() => { throw Error('unavailable') })
    usePageRefresh(() => { calls++; return wait.promise })
    bar = useRefreshFeedback(() => 'settings', ok => reports.push(ok))
    return () => null
  } })
  app.mount({})
  try {
    const result = bar.refresh()
    expect([calls, bar.refreshing.value, reports]).toEqual([1, true, []])
    wait.resolve(true); await result
    expect([bar.refreshing.value, reports]).toEqual([false, [false]])
  } finally { app.unmount() }
})
