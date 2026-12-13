import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { plugin } from 'bun'
import { createPinia } from 'pinia'
import { createRenderer, h, nextTick, reactive } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'
import { operationsApi } from '../src/api/operations.ts'
import { useSystemStore } from '../src/stores/system.ts'

plugin({ name: 'dashboard-model-table', setup(build) {
  build.onLoad({ filter: /\/ModelStats(?:Table|Row)\.vue$/ }, async ({ path }) => {
    const { descriptor } = parse(await Bun.file(path).text(), { filename: path })
    return { contents: compileScript(descriptor, { id: 'dashboard-model-table', inlineTemplate: true }).content, loader: 'ts' }
  })
} })
const { default: Table } = await import('../src/components/dashboard/ModelStatsTable.vue')

// Render the actual controls and keyed rows, including v-model and the link targets.
class Node extends EventTarget {
  constructor(readonly tag: string, public text = '') { super() }
  parent: Node | null = null
  children: Node[] = []
  props: Record<string, unknown> = {}
  selected = false
  selectedIndex = -1
  value = ''
  get options() { return this.children.filter(node => node.tag === 'option') }
  get label(): string { return this.text + this.children.map(node => node.label).join('') }
  find(tag: string): Node[] { return this.children.flatMap(node => node.tag === tag ? [node] : node.find(tag)) }
}
function detach(node: Node) {
  if (node.parent) node.parent.children.splice(node.parent.children.indexOf(node), 1)
  node.parent = null
}
const renderer = createRenderer<Node, Node>({
  createElement: tag => new Node(tag), createText: text => new Node('#text', text), createComment: () => new Node('#comment'),
  insert(node, parent, anchor) {
    detach(node)
    node.parent = parent
    parent.children.splice(anchor ? parent.children.indexOf(anchor) : parent.children.length, 0, node)
  },
  remove: detach, setText(node, text) { node.text = text }, setElementText(node, text) { node.text = text },
  patchProp(node, key, _, value) { node.props[key] = value; if (key === 'value') node.value = value },
  parentNode: node => node.parent,
  nextSibling: node => node.parent?.children[node.parent.children.indexOf(node) + 1] ?? null,
})

let unmount: (() => void) | undefined
function leave() { unmount?.(); unmount = undefined }
afterEach(() => { leave(); mock.restore() })

const item = (requests: number, success: number) => ({ requests, success, total_tokens: requests, prompt_tokens: requests, completion_tokens: 0 })
function mount(pinia = createPinia()) {
  leave()
  const props = reactive({ stats: { alpha: item(3, 1), beta: item(6, 6), other: item(8, 8) }, since: 3, until: 5 })
  const root = new Node('root')
  const app = renderer.createApp({ render: () => h(Table, props) }).use(pinia)
  app.component('RouterLink', { render() { return h('a', this.$slots.default?.()) } })
  app.mount(root)
  unmount = () => app.unmount()
  const [input] = root.find('input'), [select] = root.find('select')
  const order = () => root.find('button').map(node => node.label)
  const toggle = async () => { (root.find('button')[0].props.onClick as () => void)(); await nextTick() }
  return { root, props, input, select, order, toggle }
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
  const { root, props, toggle, input } = mount()
  await toggle()
  const links = () => root.find('a').map(node => node.props.to as { query: Record<string, string> })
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
