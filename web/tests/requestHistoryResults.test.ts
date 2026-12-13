import { expect, spyOn, test } from 'bun:test'
import { plugin } from 'bun'
import { h, nextTick } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'
import { Node, renderer } from './dashboardRenderer.ts'

plugin({ name: 'history-results', setup(build) {
  const compile = async ({ path }: { path: string }) => {
    const { descriptor } = parse(await Bun.file(path).text(), { filename: path })
    return { contents: compileScript(descriptor, { id: 'history-results', inlineTemplate: true }).content, loader: 'ts' as const }
  }
  build.onLoad({ filter: /\/RequestHistoryResults\.vue$/ }, compile)
  build.onResolve({ filter: /\/Button\.vue$/ }, ({ importer }) => importer.endsWith('/RequestHistoryResults.vue')
    ? { path: `${import.meta.dir}/../src/components/ui/Button.vue`, namespace: 'history-results-button' } : undefined)
  build.onLoad({ filter: /.*/, namespace: 'history-results-button' }, compile)
} })
const { default: Results } = await import('../src/components/logs/RequestHistoryResults.vue')

test('only the visible layout mounts row actions, retaining one focus target per request', async () => {
  const saved = ['window', 'document'].map(k => [k, Object.getOwnPropertyDescriptor(globalThis, k)] as const)
  const media = Object.assign(new EventTarget(), { matches: true })
  const remove = spyOn(media, 'removeEventListener')
  const root = new Node('root')
  const actions = () => root.find('button')
  const focus: string[] = []
  const doc = {
    activeElement: { id: '' },
    getElementById: (id: string) => actions().some(b => b.props.id === id) ? { focus: () => focus.push(id) } : null,
  }
  const rows = ['A', 'B'].map(request_id => ({ request_id, result: 'success', started_at: 1 }))
  const opened: string[] = []
  const app = renderer.createApp({ render: () => h(Results, {
    rows, sameFilters: true, showingSnapshot: false, loading: false,
    onShow: (row: typeof rows[number]) => opened.push(row.request_id),
  }) })
  try {
    Object.defineProperty(globalThis, 'window', { configurable: true, value: { matchMedia: () => media } })
    Object.defineProperty(globalThis, 'document', { configurable: true, value: doc })
    app.mount(root)
    expect(actions()).toHaveLength(2)
    const ids = actions().map(b => String(b.props.id))
    expect(new Set(ids).size).toBe(2)
    doc.activeElement.id = ids[1]
    for (const matches of [false, true]) {
      media.matches = matches
      media.dispatchEvent(new Event('change'))
      await nextTick(); await nextTick()
      expect(root.find('table')).toHaveLength(matches ? 1 : 0)
      expect(actions().map(b => b.props.id)).toEqual(ids)
      const click = actions()[1].props.onClick as () => void
      click()
    }
    expect(focus).toEqual([ids[1], ids[1]])
    expect(opened).toEqual(['B', 'B'])
  } finally {
    app.unmount()
    for (const [key, descriptor] of saved) {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor)
      else Reflect.deleteProperty(globalThis, key)
    }
  }
  expect(remove).toHaveBeenCalledTimes(1)
})
