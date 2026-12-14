import { expect, test } from 'bun:test'
import { createPinia } from 'pinia'
import { useToastStore } from '../src/stores/toast.ts'

test('a thousand notifications keep at most five expiry timers and dismissals cancel them', () => {
  const pending = new Map<number, () => void>()
  let index = 0
  const originalSet = globalThis.setTimeout
  const originalClear = globalThis.clearTimeout
  globalThis.setTimeout = ((fn: () => void) => {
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
  } finally {
    store.$dispose()
    globalThis.setTimeout = originalSet
    globalThis.clearTimeout = originalClear
  }
  expect(pending.size).toBe(0)
})
