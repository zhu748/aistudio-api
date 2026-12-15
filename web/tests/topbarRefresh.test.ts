import { expect, test } from 'bun:test'
import { createPinia } from 'pinia'
import { h, nextTick } from 'vue'
import { refreshCurrentPage, usePageRefresh, useRefreshFeedback } from '../src/composables/usePageRefresh.ts'
import { Node, renderer } from './dashboardRenderer.ts'

const { default: Topbar } = await import('../src/components/layout/Topbar.vue')
const { default: PageLoadError } = await import('../src/views/PageLoadError.vue')

for (const ok of [true, false]) {
  test(`topbar stays focusable, rejects repeat activation and can refresh again (first result: ${ok})`, async () => {
    const root = new Node('root')
    const read = Promise.withResolvers<boolean>()
    const reports: boolean[] = []
    const events: Promise<void>[] = []
    let reads = 0
    const app = renderer.createApp({ setup() {
      usePageRefresh(() => ++reads === 1 ? read.promise : true)
      const bar = useRefreshFeedback(() => 'requests', result => reports.push(result))
      return () => h(Topbar, {
        title: '请求记录', navigationOpen: false, refreshing: bar.refreshing.value,
        onRefresh() { events.push(bar.refresh()) },
      })
    } }).use(createPinia())
    app.component('RouterLink', { render: () => null })
    app.mount(root)
    try {
      const button = () => root.find('button').find(node => node.props['aria-label'] === '刷新当前页面')!
      const initial = button()
      const click = () => (button().props.onClick as () => void)()
      click()
      click() // before the DOM patch, the parent still owns the pending read
      await nextTick()
      const before = events.length
      click()
      expect([events.length, reads, reports]).toEqual([before, 1, []])
      expect(button()).toBe(initial)
      expect(button().props.disabled).toBeFalsy()
      expect(button().props).toMatchObject({ 'aria-disabled': true, 'aria-busy': true })
      read.resolve(ok)
      await Promise.all(events)
      await nextTick()
      expect(button()).toBe(initial)
      expect(button().props).toMatchObject({ 'aria-disabled': false, 'aria-busy': false })
      click()
      await Promise.all(events)
      expect([reads, reports]).toEqual([2, [ok, true]])
    } finally { app.unmount() }
  })
}

test('a missing page bundle cannot report successful data refresh or poison the next view', async () => {
  const root = new Node('root')
  const app = renderer.createApp(PageLoadError)
  app.mount(root)
  try {
    expect(await refreshCurrentPage()).toBe(false)
    expect(root.label).toContain('重新加载控制台')
  } finally { app.unmount() }
  expect(await refreshCurrentPage()).toBe(true)
})
