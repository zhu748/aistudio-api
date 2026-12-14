import { expect, mock, test } from 'bun:test'
import { effectScope } from 'vue'
import type { Router } from 'vue-router'
import { createHistoryReturns, trackHistoryBranches } from '../src/composables/historyEntry.ts'

const controls = () => createHistoryReturns<string>(text => text.length)
const entry = (position: number) => ({ position, path: '/same' })

test('only a committed push cuts the Forward branch for both views; leaving the layout detaches both hooks', () => {
  const previous = Object.getOwnPropertyDescriptor(globalThis, 'window')
  const scope = effectScope()
  const removeBefore = mock()
  const removeAfter = mock()
  const history = { state: { position: 1, current: '/accounts' } }
  Object.defineProperty(globalThis, 'window', { configurable: true, value: { history } })
  try {
    const first = controls(), second = controls()
    const beforeResolve = mock(() => removeBefore)
    const afterEach = mock(() => removeAfter)
    scope.run(() => trackHistoryBranches({ beforeResolve, afterEach } as unknown as Router, first, second))
    const before = beforeResolve.mock.calls[0][0]
    const after = afterEach.mock.calls[0][0]
    first.save(entry(1), 'older')
    first.save(entry(3), 'newer')
    second.save(entry(4), 'other')

    before()
    after({ fullPath: '/settings' }, {}, new Error('cancelled'))
    // Traversal to the last entry has no forward URL.
    history.state = { position: 3, current: '/same' }
    before()
    after({ fullPath: '/same' })
    expect(first.take(entry(3))).toBe('newer')

    history.state = { position: 1, current: '/accounts' }
    before()
    after({ fullPath: '/accounts' })
    first.save(entry(3), 'edited')
    before()
    history.state = { position: 2, current: '/settings' }
    after({ fullPath: '/settings' })
    for (const [slot, position, value] of [[first, 3, undefined], [second, 4, undefined], [first, 1, 'older']] as const) {
      history.state = { position, current: '/same' }
      before()
      after({ fullPath: '/same' })
      expect(slot.take(entry(position))).toBe(value)
    }
  } finally {
    scope.stop()
    if (previous) Object.defineProperty(globalThis, 'window', previous)
    else Reflect.deleteProperty(globalThis, 'window')
  }
  expect(removeBefore).toHaveBeenCalledTimes(1)
  expect(removeAfter).toHaveBeenCalledTimes(1)
})

test('oversize is measured in UTF-16 units including the path; never return partial controls', () => {
  const store = controls()
  const text = '🌍'.repeat(4093) + 'A'
  expect(text.length + entry(1).path.length).toBe(8192)
  store.save(entry(1), text)
  store.save(entry(2), text + 'B')
  store.commit(1, 1)
  expect(store.take(entry(1))).toBe(text)
  store.commit(2, 2)
  expect(store.take(entry(2))).toBeNull()
})

test('the four most recent distinct exits survive; cutting a branch trims lost-scope protection too', () => {
  const store = controls()
  for (let i = 1; i <= 1000; i++) store.save(entry(i), String(i))
  store.save(entry(997), 'latest')
  store.save(entry(1001), 'more')
  function take(position: number) {
    store.commit(position, position)
    return store.take(entry(position))
  }
  expect(take(997)).toBe('latest')
  expect(take(998)).toBeNull()
  expect(take(999)).toBe('999')
  expect(take(1000)).toBe('1000')
  expect(take(1001)).toBe('more')
  store.commit(500, 499)
  expect(take(500)).toBeUndefined()
  expect(take(499)).toBeNull()
  store.commit(1, 0)
  expect(take(1)).toBeUndefined()
})
