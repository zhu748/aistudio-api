import { expect, test } from 'bun:test'
import { plugin } from 'bun'
import { createPinia } from 'pinia'
import { createRenderer, defineComponent, h, nextTick } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'
import { createMemoryHistory, createRouter } from 'vue-router'
import { useAccountsStore } from '../src/stores/accounts.ts'

// Mount the real view with its real store; only observe the group control and table at their prop boundary.
plugin({ name: 'account-group-view', setup(build) {
  build.onLoad({ filter: /.*/, namespace: 'account-group-view' }, async () => {
    const path = `${import.meta.dir}/../src/views/AccountsView.vue`
    const { descriptor } = parse(await Bun.file(path).text(), { filename: path })
    return { contents: compileScript(descriptor, { id: 'account-groups', inlineTemplate: true }).content, loader: 'ts' }
  })
  build.onResolve({ filter: /\.vue$/ }, ({ path, importer }) => {
    if (importer === 'account-group-view:AccountsView') return { path, namespace: 'account-group-child' }
  })
  build.onLoad({ filter: /.*/, namespace: 'account-group-child' }, ({ path }) => {
    const tag = path.split('/').pop()!.split('.')[0]!
    const child = defineComponent({ props: ['modelValue', 'options', 'accounts', 'groupFiltered'], setup(props, { attrs, slots }) {
      return () => h(tag, { ...attrs, ...props }, slots.groups?.())
    } })
    return { exports: { default: child }, loader: 'object' }
  })
} })
const { default: View } = await import('account-group-view:AccountsView')

test('account group tabs have distinct scopes and preserve the selected name across pool refreshes', async () => {
  const elements = new Map<string, Record<string, unknown>>()
  const renderer = createRenderer<object, Record<string, unknown>>({
    createElement(tag) { const el = {}; elements.set(tag, el); return el },
    createText: () => ({}), createComment: () => ({}), patchProp(el, key, _, value) { el[key] = value },
    insert() {}, remove() {}, setText() {}, setElementText() {}, parentNode: () => null, nextSibling: () => null,
  })
  const pinia = createPinia(), store = useAccountsStore(pinia)
  const row = (id: string, group: string) => ({ id, group, name: id, email: null, created_at: '', auth_user: '0', enabled: true })
  store.groups = ['ALL', 'default', 'Empty']
  const app = renderer.createApp(View).use(pinia).use(createRouter({ history: createMemoryHistory(), routes: [] }))
  app.mount({})
  try {
    const control = elements.get('SegmentedControl')!, table = elements.get('AccountTable')!
    const options = () => control.options as { value: string; label: string; count?: number }[]
    const ids = () => (table.accounts as {id: string}[]).map(a => a.id)
    const choose = async (label: string) => {
      const { value } = options().find(item => item.label === label)!
      ;(control['onUpdate:modelValue'] as (value: string) => void)(value)
      await nextTick()
      expect(control.modelValue).toBe(value)
    }
    const summary = elements.get('AccountPoolSummary')!
    expect(options()[0].count).toBeUndefined()
    expect(summary.available).toBe(false)
    store.accounts = [row('one', 'ALL'), row('two', 'Blue'), row('three', 'all'), row('four', 'group:ALL'), row('five', '')]
    store.hasList = store.listReady = true
    await nextTick()
    expect(summary.available).toBe(true)
    expect(options().map(o => o.label)).toEqual(['全部分组', 'ALL', 'Blue', 'Empty', 'all', 'default', 'group:ALL'])
    expect(options()[0]).toMatchObject({ value: control.modelValue, count: 5 })
    expect(new Set(options().map(o => o.value)).size).toBe(options().length)
    expect(ids()).toEqual(['one', 'two', 'three', 'four', 'five'])
    for (const [label, expected] of [['Blue', ['two']], ['all', ['three']], ['group:ALL', ['four']], ['default', ['five']], ['Empty', []], ['ALL', ['one']]] as const) {
      await choose(label)
      expect(ids()).toEqual(expected)
      expect(table.groupFiltered).toBe(true)
    }
    store.accounts = [row('two', 'Blue')]
    store.groups = ['Blue']
    await nextTick()
    expect(options().some(o => o.label === 'ALL')).toBe(false)
    expect(ids()).toEqual([]) // A disappearing group must not silently broaden to the whole pool.
    store.accounts.push(row('new', 'ALL'))
    await nextTick()
    expect(ids()).toEqual(['new'])
    ;(table.onClearGroupFilter as () => void)()
    await nextTick()
    expect(table.groupFiltered).toBe(false)
    expect(ids()).toEqual(['two', 'new'])
    await choose('Blue')
    await choose('全部分组')
    expect(ids()).toEqual(['two', 'new'])
  } finally { app.unmount() }
})
