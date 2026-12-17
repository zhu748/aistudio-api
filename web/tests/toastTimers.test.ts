import { expect, test } from 'bun:test'
import { createPinia } from 'pinia'
import { useToastStore } from '../src/stores/toast.ts'

test('a thousand notifications keep at most five expiry timers and dismissals cancel them', () => {
  const pending = new Map<number, () => void>()
  const delays: number[] = []
  let index = 0
  const originalSet = globalThis.setTimeout
  const originalClear = globalThis.clearTimeout
  globalThis.setTimeout = ((fn: () => void, delay: number) => {
    delays.push(delay)
    pending.set(++index, fn)
    return index
  }) as unknown as typeof setTimeout
  globalThis.clearTimeout = ((id: number) => pending.delete(id)) as unknown as typeof clearTimeout
  const store = useToastStore(createPinia())
  try {
    for (let i = 0; i < 1000; i++) {
      store.info(String(i))
      expect(pending.size).toBeLessThanOrEqual(5)
    }
    expect(store.toasts.map(({ message }) => message)).toEqual(['995', '996', '997', '998', '999'])
    store.remove(store.toasts[2]!.id)
    expect(pending.size).toBe(4)
    pending.values().next().value!()
    expect(pending.size).toBe(3)
    expect(store.toasts.map(({ message }) => message)).toEqual(['996', '998', '999'])
    store.info('persistent', 0)
    expect(pending.size).toBe(3)
    store.clear()
    expect(store.visible).toEqual([])
    expect(pending.size).toBe(0)
    store.info('new session')
    expect(pending.size).toBe(1)
    const stale = pending.values().next().value!
    store.clear()
    delays.length = 0
    store.info('a')
    store.warning('b')
    store.error('c')
    store.success('d')
    store.error('e', 17)
    expect(delays).toEqual([3000, 3500, 4000, 3000, 17])
    const newest = pending.get(index)!
    stale()
    expect(store.visible.map(t => t.type)).toEqual(['error', 'success', 'error', 'warning', 'info'])
    newest()
    expect(store.visible.map(t => t.message)).toEqual(['d', 'c', 'b', 'a'])
    expect(pending.size).toBe(4)
  } finally {
    store.$dispose()
    globalThis.setTimeout = originalSet
    globalThis.clearTimeout = originalClear
  }
  expect(pending.size).toBe(0)
})
