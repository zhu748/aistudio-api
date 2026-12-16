import { expect, mock, test } from 'bun:test'
import { defineComponent, h, nextTick, shallowRef } from 'vue'
import { createMemoryHistory, createRouter } from 'vue-router'
import { createDirectoryFilters } from '../src/components/accounts/directoryFilters.ts'
import { provideDirectoryReading, useDirectoryReading } from '../src/components/accounts/directoryReading.ts'
import { getToken, setToken } from '../src/api/client.ts'
import { Node, renderer } from './dashboardRenderer.ts'

// No browser layout in the renderer: model two groups and two differently
// sized card layouts. The real memory router commits and remounts the view.
test.each([
  'layout', 'clamp', 'same', 'unchanged width', 'changed width', 'gap', 'quota grid', 'detail', 'unknown', 'replaced', 'new date',
  'gone', 'collapsed', 'filter', 'status', 'group', 'login', 'pointerdown', 'wheel', 'touchstart',
  'keydown', 'focus', 'scroll', 'hidden', 'next visit', 'new push', 'cancelled',
])('account directory return: %s', async mode => {
  const id = 'A + # 账号'
  const row = { id, edit_instance: 'a'.repeat(32), created_at: 'yesterday' }
  const token = getToken()
  const filters = createDirectoryFilters()
  const history = { state: { current: '/accounts', position: 1 } }
  const scrollTo = mock()
  const win = Object.assign(new EventTarget(), { history, scrollTo, scrollY: 900, innerHeight: 600, innerWidth: 1300 })
  let visits = 0
  let frame: FrameRequestCallback | undefined
  const box = (top: number, height: number) => ({ top, bottom: top + height, height })
  const summary = {
    classList: { contains: (s: string) => s === 'account-summary' },
    querySelector: () => ({ id: 'account-detail-' + id }),
    getBoundingClientRect: () => visits === 1 || mode === 'same' ? box(60, mode === 'quota grid' ? 10 : 100) : box(140, 200),
  }
  const lookup = mock((name: string) => name === 'account-detail-' + id ? { closest: () => summary } : null)
  const panel = {
    hasAttribute: (s: string) => s === 'data-account-rows',
    children: Array.from({ length: 128 }, (_, i) => ({
      firstElementChild: i === 47 ? summary : null,
      getBoundingClientRect: mock(() => box((i - 47) * 150 + 50, mode === 'gap' ? 18 : 140)),
    })),
  }
  const root = {
    children: [
      { getBoundingClientRect: () => box(-8000, 500) },
      { getBoundingClientRect: () => box(-7200, 20000), lastElementChild: panel },
    ],
    contains: (el: unknown) => el === summary && mode !== 'collapsed',
  }
  const doc = Object.assign(new EventTarget(), {
    activeElement: { closest: () => mode === 'focus' ? {} : null }, hidden: mode === 'hidden',
    documentElement: { scrollHeight: mode === 'clamp' ? 1440 : 3000 },
    querySelector: () => ({ getBoundingClientRect: () => box(0, 80) }), getElementById: lookup,
  })
  const globals = { window: win, document: doc,
    requestAnimationFrame(fn: FrameRequestCallback) { frame = fn; return 1 },
    cancelAnimationFrame() { frame = undefined } }
  const reset = Object.entries(globals).map(([key, value]) => {
    const previous = Object.getOwnPropertyDescriptor(globalThis, key)
    Object.defineProperty(globalThis, key, { value, configurable: true })
    return () => previous ? Object.defineProperty(globalThis, key, previous) : Reflect.deleteProperty(globalThis, key)
  })
  const router = createRouter({ history: createMemoryHistory(), routes: [
    { name: 'accounts', path: '/accounts', component: {} }, { name: 'requests', path: '/requests', component: {} },
  ] })
  let slot!: ReturnType<typeof provideDirectoryReading>
  const page = defineComponent({
    setup() {
      visits++
      useDirectoryReading(shallowRef(root as unknown as HTMLElement), key => {
        if (key !== id || mode === 'unknown' || (visits > 1 && mode === 'gone')) return
        return row
      }, () => mode !== 'detail', () => !mode.endsWith('width'))
      return () => null
    },
  })
  const app = renderer.createApp({
    setup() {
      slot = provideDirectoryReading(filters)
      return () => router.currentRoute.value.name === 'accounts' ? h(page) : null
    },
  })
  try {
    await router.push('/accounts')
    app.use(router).mount(new Node('root'))
    if (mode === 'cancelled') {
      const remove = router.beforeEach(() => false)
      await router.push('/requests')
      remove()
      expect(panel.children.every(el => !el.getBoundingClientRect.mock.calls.length)).toBe(true)
    }
    history.state = { current: '/requests', position: 2 }
    slot.commit(2, 1)
    await router.push('/requests')
    expect(panel.children.filter(el => el.getBoundingClientRect.mock.calls.length).length).toBeLessThanOrEqual(8)
    if (mode === 'replaced') row.edit_instance = 'b'.repeat(32)
    if (mode === 'new date') row.created_at = 'today'
    if (mode === 'filter') filters.searchKeyword.value = 'A'
    if (mode === 'group') filters.selectedGroupKey.value = 'group:test'
    if (mode === 'status') filters.statusFilter.value = 'disabled'
    if (mode === 'login') setToken(token)
    if (mode === 'changed width') win.innerWidth = 390
    history.state = { current: '/accounts', position: 1 }
    slot.commit(1, mode === 'new push' ? 0 : 1)
    await router.push('/accounts')
    if (mode === 'scroll') win.scrollY = 890
    if (mode === 'clamp') win.scrollY = 840
    if (mode === 'next visit') history.state.position++
    win.dispatchEvent(new Event(mode))
    frame?.(performance.now())
    await nextTick()
    if (mode === 'layout' || mode === 'changed width' || mode === 'cancelled' || mode === 'clamp') {
      expect(scrollTo).toHaveBeenCalledWith({ top: win.scrollY + 100 })
      expect(scrollTo).toHaveBeenCalledTimes(1)
    } else expect(scrollTo).not.toHaveBeenCalled()
    if (['wheel', 'touchstart', 'keydown', 'pointerdown', 'unchanged width', 'login', 'new push'].includes(mode))
      expect(lookup).not.toHaveBeenCalled()
  } finally {
    app.unmount()
    for (const restore of reset) restore()
    if (mode === 'login') setToken(token)
  }
})
