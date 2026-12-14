import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { createMemoryHistory, createRouter } from 'vue-router'
import { createPinia } from 'pinia'
import { h, nextTick, reactive } from 'vue'
import { Node, renderer } from './dashboardRenderer.ts'
import { operationsApi } from '../src/api/operations.ts'
import { useSystemStore } from '../src/stores/system.ts'

const { default: Table } = await import('../src/components/dashboard/ModelStatsTable.vue')

let unmount: (() => void) | undefined
function leave() { unmount?.(); unmount = undefined }
afterEach(() => { leave(); mock.restore() })

const item = (requests: number, success: number) => ({ requests, success, total_tokens: requests, prompt_tokens: requests, completion_tokens: 0 })
function mount(pinia = createPinia()) {
  leave()
  const props = reactive({ stats: { alpha: item(3, 1), beta: item(6, 6), other: item(8, 8) }, since: 3, until: 5 })
  const root = new Node('root')
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/requests', component: {} }] })
  const app = renderer.createApp({ render: () => h(Table, props) }).use(pinia).use(router)
  app.mount(root)
  unmount = () => app.unmount()
  const [input] = root.find('input'), [select] = root.find('select')
  const order = () => root.find('button').map(node => node.label)
  const toggle = async () => { (root.find('button')[0].props.onClick as () => void)(); await nextTick() }
  return { root, router, props, input, select, order, toggle }
}

test('drill-down survives returning to the dashboard but not clearing history or changing sessions', async () => {
  const pinia = createPinia()
  const store = useSystemStore(pinia)
  const ui = mount(pinia)
  ui.input.value = 'A'
  ui.input.dispatchEvent(new Event('input'))
  for (const option of ui.select.options) option.selected = option.value === 'errors'
  ui.select.dispatchEvent(new Event('change'))
  await nextTick()
  expect(ui.order()).toEqual(['alpha', 'beta'])
  await ui.toggle()
  const clear = spyOn(operationsApi, 'clearRequests').mockRejectedValueOnce(new Error('not cleared'))
  await expect(store.clearRequestHistory()).rejects.toThrow('not cleared')
  const back = mount(pinia)
  expect(back.input.value).toBe('A')
  expect(back.select.options[back.select.selectedIndex].value).toBe('errors')
  expect(back.order()).toEqual(['alpha', 'beta'])
  expect(back.root.find('button')[0].props['aria-expanded']).toBe(true)
  clear.mockResolvedValue({ removed: 17 })
  leave()
  await store.clearRequestHistory()
  const fresh = mount(pinia)
  expect(fresh.order()).toEqual(['other', 'beta', 'alpha'])
  expect(fresh.input.value).toBe('')
  expect(fresh.root.label).not.toContain('查看调用记录')
  await fresh.toggle()
  fresh.input.value = 'other'
  fresh.input.dispatchEvent(new Event('input'))
  await nextTick()
  expect(fresh.order()).toEqual(['other'])
  leave()
  store.resetSessionSnapshots()
  const signedInAgain = mount(pinia)
  expect(signedInAgain.input.value).toBe('')
  expect(signedInAgain.root.label).not.toContain('查看调用记录')
})

test('an expanded row follows changed bounds and a replacement response for the same model', async () => {
  const { root, router, props, toggle, input } = mount()
  await toggle()
  const links = () => root.find('a').map(node => router.resolve(String(node.props.href)))
  expect(links()).toHaveLength(7)
  props.until = 8
  await nextTick()
  expect(links().every(link => link.query.until === '8')).toBe(true)
  props.stats.other = item(12, 10)
  await nextTick()
  expect(root.label).toContain('输入 12')
  expect(links()[1].query).toEqual({ model: 'other', since: '3', until: '8', result: 'failed' })
  input.value = 'alpha'
  input.dispatchEvent(new Event('input'))
  await nextTick()
  expect(links().map(link => link.query.model)).toEqual(['alpha', 'alpha'])
  input.value = ''
  input.dispatchEvent(new Event('input'))
  await nextTick()
  expect(root.label).toContain('输入 12')
  await toggle()
  expect(links()).toHaveLength(6)
})

test.each(['模型 /+?&=%#', '未识别模型'])('model links preserve router navigation and native clicks for %s', async name => {
  const { root, router, props, toggle } = mount()
  Object.assign(props.stats, {
    [name]: { ...item(12, 10), accounts: [{ ...item(12, 10), name: '无账号', account_id: '未调度' }] },
  })
  await nextTick()
  await toggle()
  props.since = 3.125
  props.until = 8.875
  await nextTick()
  const [all, failed, detail, account] = root.find('a')
  const query = { model: name === '未识别模型' ? '__unknown__' : name, since: '3.125', until: '8.875' }
  expect(detail.props.href).toBe(all.props.href)
  expect(router.resolve(String(account.props.href)).query).toEqual({ ...query, account_id: '__unassigned__' })

  async function click(node: Node, init: object = {}) {
    const event = Object.assign(new Event('click', { cancelable: true }), init)
    await (node.props.onClick as (event: Event) => Promise<unknown>)(event)
    return event.defaultPrevented
  }
  for (const modifiers of [{ ctrlKey: true }, { metaKey: true }, { shiftKey: true }, { button: 1 }]) {
    expect(await click(failed, modifiers)).toBe(false)
    expect(router.currentRoute.value.path).toBe('/')
  }
  for (const link of [all, failed, detail]) {
    expect(await click(link)).toBe(true)
    expect(router.currentRoute.value.fullPath).toBe(String(link.props.href))
    expect(router.currentRoute.value.path).toBe('/requests')
    expect(router.currentRoute.value.query).toEqual(link === failed ? { ...query, result: 'failed' } : query)
  }
})
