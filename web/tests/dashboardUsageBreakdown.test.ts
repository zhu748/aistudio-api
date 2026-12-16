import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { h, nextTick, reactive } from 'vue'
import { createMemoryHistory, createRouter, stringifyQuery, type LocationQueryRaw } from 'vue-router'
import { Node, renderer } from './dashboardRenderer.ts'

const { default: Usage } = await import('../src/components/dashboard/UsageBreakdown.vue')
let unmount: () => void
afterEach(() => { unmount(); mock.restore() })

const value = { name: 'same', requests: 8, total_tokens: 1234, success_rate: 0 as number | null }
function mount(base = '') {
  const stats = {
    accounts: { a: { ...value }, b: { ...value } },
    keys: { a: { ...value }, b: { ...value } },
    since: 1, until: 2,
  }
  const props = reactive({ stats, by: 'accounts' as 'accounts' | 'keys' })
  const root = new Node('root')
  const router = createRouter({
    history: createMemoryHistory(base),
    routes: [{ path: '/requests', component: {} }],
    ...(base === '/custom' ? {
      stringifyQuery: (query: LocationQueryRaw) => stringifyQuery(Object.fromEntries(Object.entries(query).reverse())),
    } : {}),
  })
  const app = renderer.createApp({ render: () => h(Usage, props) }).use(router)
  let mounts = 0
  app.mixin({ mounted() { mounts++ } })
  app.mount(root)
  unmount = () => app.unmount()
  return { router, props, root, stats, mounts: () => mounts }
}

test('fresh snapshots keep unchanged distribution links and do not rematch a rolling window', async () => {
  const { props, router, root, stats } = mount()
  const [a, b] = root.find('a')
  const original = a.props.href
  const resolve = spyOn(router, 'resolve')
  props.stats = structuredClone(stats)
  await nextTick()
  expect(resolve).not.toHaveBeenCalled()
  props.stats.accounts.b = { ...value, name: 'new', requests: 4321, success_rate: null, total_tokens: 1000000 }
  await nextTick()
  expect(root.find('a')[0]).toBe(b)
  expect(b.props.title).toBe('new')
  expect(root.find('tr')[1].find('td').map(cell => cell.label))
    .toEqual(['new', (4321).toLocaleString(), '—', (1000000).toLocaleString()])
  expect(root.find('tr')[2].find('td')[2].label).toBe('0.0%')
  props.stats.since = 0
  props.stats.until = 5.25
  await nextTick()
  expect(resolve).not.toHaveBeenCalled()
  expect(root.find('a')[1]).toBe(a)
  expect(a.props.href).not.toBe(original)
  expect(a.props.href).toBe('/requests?since=0&until=5.25&account_id=a')
  expect(b.props.href).toBe('/requests?since=0&until=5.25&account_id=b')
  Object.assign(props.stats, { accounts: {} })
  await nextTick()
  expect(root.find('a')).toHaveLength(0)
  expect(root.label).toContain('暂无账号调用')
})

test.each(['/console/', '/ui/#/admin', '/custom'])('distribution targets match router encoding under %s', async base => {
  const { props, router, root } = mount(base)
  const ids = ['未调度', '匿名', 'x&key_id=other', '账号 🌐 /%2F?+ #&=\n', 'a', 'b']
  for (const by of ['accounts', 'keys'] as const) {
    props.by = by
    Object.assign(props.stats[by], Object.fromEntries(ids.map(id => [id, { ...value }])))
    props.stats.until += 0.125
    await nextTick()
    const rows = root.find('tr').slice(1)
    expect(rows).toHaveLength(ids.length)
    for (const row of rows) {
      const id = String(row.props['data-stats-row'])
      const query = {
        since: '1', until: String(props.stats.until),
        ...(by === 'accounts'
          ? { account_id: id === '未调度' ? '__unassigned__' : id }
          : { key_id: id === '匿名' ? '__anonymous__' : id }),
      }
      const [link] = row.find('a')
      expect(link.props.href).toBe(router.resolve({ path: '/requests', query }).href)
      expect(link.props['data-stats-link']).toBe(by)
      expect(link.label).toBe(by === 'accounts' ? 'same' : id)
    }
  }
})

test.each(['', '/custom'])('activation after switching tables uses the current key filter (%s)', async base => {
  const { props, root, router } = mount(base)
  const [link] = root.find('a')
  props.by = 'keys'
  props.stats.since = 1.25
  await nextTick()
  expect(root.find('a')[0]).toBe(link)
  const click = async (init: object) => {
    const event = Object.assign(new Event('click', { cancelable: true }), init)
    await (link.props.onClick as (event: Event) => Promise<unknown>)(event)
    return event.defaultPrevented
  }
  for (const opts of [{ ctrlKey: true }, { metaKey: true }, { shiftKey: true }, { altKey: true }, { button: 1 }]) {
    expect(await click(opts)).toBe(false)
    expect(router.currentRoute.value.path).toBe('/')
  }
  expect(await click({ detail: 0 })).toBe(true)
  expect(router.currentRoute.value.href).toBe(String(link.props.href))
  expect(router.currentRoute.value.query).toEqual({ since: '1.25', until: '2', key_id: 'a' })
})

test.each(['accounts', 'keys'] as const)('a growing %s table reuses navigation without losing real links', async by => {
  const { props, root, router, mounts } = mount()
  props.by = by
  await nextTick()
  const initial = mounts()
  const rows = Object.fromEntries(Array.from({ length: 64 }, (_, i) => [`id+${i}`, { ...value }]))
  Object.assign(props.stats, { [by]: rows })
  await nextTick()
  const links = root.find('a')
  expect(links).toHaveLength(64)
  expect(links[42].props.href).toBe(`/requests?since=1&until=2&${by === 'accounts' ? 'account' : 'key'}_id=id%2B42`)
  expect(mounts()).toBe(initial)
  const create = spyOn(router.options.history, 'createHref')
  Object.assign(props.stats, { [by]: structuredClone(rows) })
  await nextTick()
  expect(create).not.toHaveBeenCalled()
  expect(root.find('a')[42]).toBe(links[42])
  Object.assign(props.stats, { [by]: {} })
  await nextTick()
  expect(root.find('a')).toHaveLength(0)
  Object.assign(props.stats, { [by]: { 'new id': { ...value } } })
  await nextTick()
  expect(root.find('a')[0].props.href).toEndWith('=new+id')
  expect(mounts()).toBe(initial)
})

test('a fixed range still updates each displayed field and a new ID with identical values', async () => {
  const { props, root } = mount()
  const [a] = root.find('a')
  const cells = () => root.find('tr')[1].find('td').map(cell => cell.label)
  props.stats.accounts.a.name = 'renamed'
  await nextTick()
  expect(a.props.title).toBe('renamed')
  expect(cells()[0]).toBe('renamed')
  props.stats.accounts.a.requests++
  await nextTick()
  expect(cells()[1]).toBe('9')
  props.stats.accounts.a.success_rate = null
  await nextTick()
  expect(cells()[2]).toBe('—')
  props.stats.accounts.a.total_tokens = 42
  await nextTick()
  expect(cells()[3]).toBe('42')
  Object.assign(props.stats, { accounts: { c: props.stats.accounts.a, b: props.stats.accounts.b } })
  await nextTick()
  expect(root.find('a')[0]).not.toBe(a)
  expect(root.find('a')[0].props.href).toBe('/requests?since=1&until=2&account_id=c')
})

test.each(['', '/custom'])('pending navigation keeps the activated filter during a reorder and another click (%s)', async base => {
  const { props, root, router } = mount(base)
  const [a, b] = root.find('a')
  const first = a.props.href
  const entered = Promise.withResolvers<void>()
  const resume = Promise.withResolvers<void>()
  router.beforeEach(async () => { entered.resolve(); await resume.promise })
  const click = (link: Node, detail: number, ctrlKey = false) => {
    const event = Object.assign(new Event('click', { cancelable: true }), { detail, ctrlKey })
    const done = (link.props.onClick as (event: Event) => Promise<unknown>)(event)
    expect(event.defaultPrevented).toBe(!ctrlKey)
    return done
  }
  const opening = click(a, 0)
  await entered.promise
  props.stats.accounts.b.requests++
  props.stats.until = 8.125
  await nextTick()
  expect(root.find('a')[0]).toBe(b)
  expect(a.props.href).not.toBe(first)
  await click(b, 1, true)
  resume.resolve()
  await opening
  expect(router.currentRoute.value.href).toBe(first)
  await click(b, 1)
  expect(router.currentRoute.value.href).toBe(b.props.href)
  expect(router.currentRoute.value.query).toEqual({ since: '1', until: '8.125', account_id: 'b' })
})
