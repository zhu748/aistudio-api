import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { createMemoryHistory, createRouter, stringifyQuery, type LocationQueryRaw, type RouterOptions } from 'vue-router'
import { createPinia } from 'pinia'
import { h, isVNode, nextTick, reactive } from 'vue'
import { Node, renderer } from './dashboardRenderer.ts'
import { operationsApi } from '../src/api/operations.ts'
import { useSystemStore } from '../src/stores/system.ts'

const { default: Table } = await import('../src/components/dashboard/ModelStatsTable.vue')

let unmount: (() => void) | undefined
function leave() { unmount?.(); unmount = undefined }
afterEach(() => { leave(); mock.restore() })

const item = (requests: number, success: number) => ({ requests, success, total_tokens: requests, prompt_tokens: requests, completion_tokens: 0 })
function mount(pinia = createPinia(), options: Partial<RouterOptions> = {}) {
  leave()
  const props = reactive({ stats: { alpha: item(3, 1), beta: item(6, 6), other: item(8, 8) }, since: 3, until: 5 })
  const root = new Node('root')
  const router = createRouter({ history: createMemoryHistory(), ...options, routes: [{ path: '/requests', component: {} }] })
  const app = renderer.createApp({ render: () => h(Table, props) }).use(pinia).use(router)
  let mounts = 0
  const caches = new Map<unknown[], string | undefined>()
  app.mixin({
    mounted() { mounts++; caches.set(this.$.renderCache, this.$props.name) },
    beforeUnmount() { caches.delete(this.$.renderCache) },
  })
  app.mount(root)
  unmount = () => app.unmount()
  const [input] = root.find('input'), [select] = root.find('select')
  const order = () => root.find('button').map(node => node.label)
  const toggle = async (index = 0) => { (root.find('button')[index].props.onClick as () => void)(); await nextTick() }
  return { root, router, props, input, select, order, toggle, caches, mounts: () => mounts }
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

test('an expanded model distinguishes missing optional counts from zero', async () => {
  const { root, props, toggle } = mount()
  await toggle()
  expect(root.label).toContain('思考 —')
  expect(root.label).toContain('缓存 —')
  Object.assign(props.stats.other, { reasoning_tokens: 0, cached_tokens: 0 })
  await nextTick()
  expect(root.label).toContain('思考 0')
  expect(root.label).toContain('缓存 0')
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

test('rolling bounds update the native links without matching the same route for every row', async () => {
  const { root, router, props } = mount()
  const links = root.find('a')
  const before = links.map(link => link.props.href)
  const resolve = spyOn(router, 'resolve')
  props.since = 1740053427.125
  props.until = 1740057027.875
  await nextTick()
  expect(resolve).not.toHaveBeenCalled()
  expect(links).toHaveLength(6)
  expect(links.every((link, i) => link.props.href !== before[i])).toBe(true)
})

test.each(['/console/', '/ui/#/admin', '/custom'])('stats links match router resolution under %s', async base => {
  const { root, props, router } = mount(createPinia(), {
    history: createMemoryHistory(base),
    ...(base === '/custom' ? {
      stringifyQuery: (query: LocationQueryRaw) => stringifyQuery(Object.fromEntries(Object.entries(query).reverse())),
    } : {}),
  })
  const models = ['未识别模型', '模型 + /?&=%#^|{}[`]"\t', 'x&result=failed', '🌐 e\u0301', 'a%2Fb', '__unknown__']
  Object.assign(props.stats, Object.fromEntries(models.map(model => [model, item(12, 9)])))
  for (const [since, until] of [[0, 1.25], [undefined, 92.875], [1e-8, undefined], [undefined, undefined]]) {
    Object.assign(props, { since, until })
    await nextTick()
    const rows = root.find('tr').slice(1)
    expect(rows.length).toBe(models.length + 3)
    for (const row of rows) {
      const name = row.props['data-stats-row']
      const query = {
        model: name === '未识别模型' ? '__unknown__' : String(name),
        ...(since == null ? {} : { since: String(since) }),
        ...(until == null ? {} : { until: String(until) }),
      }
      const [all, failed] = row.find('a')
      expect(all.props.href).toBe(router.resolve({ path: '/requests', query }).href)
      expect(failed.props.href).toBe(router.resolve({ path: '/requests', query: { ...query, result: 'failed' } }).href)
    }
  }
})

test('replacement snapshots update only changed summaries, not fresh but hidden breakdowns', async () => {
  const { props, root, toggle } = mount()
  // Watch the actual text as well as new event bindings. Even when the
  // server replaces every object, untouched summaries should skip both.
  const snapshot = () => new Map(root.find('tr').filter(row => 'data-stats-row' in row.props)
    .map(row => [row.props['data-stats-row'], { label: row.label, click: row.find('button')[0]?.props.onClick }]))
  let previous = snapshot()
  const updates = () => {
    const next = snapshot()
    const changed = [...next.keys()].filter(name => previous.get(name)?.label !== next.get(name)?.label ||
      previous.get(name)?.click !== next.get(name)?.click)
    previous = next
    return changed
  }
  const breakdown = (name: string) => ({
    ...item(8, 8), finish_reasons: { [name]: 8 }, accounts: [{ ...item(8, 8), account_id: name, name }],
  })
  props.stats = { alpha: item(3, 1), beta: item(6, 6), other: breakdown('fresh') }
  await nextTick()
  expect(updates()).toEqual([])
  props.stats = { alpha: item(4, 2), beta: item(6, 6), other: breakdown('newer') }
  await nextTick()
  expect(updates()).toEqual(['alpha'])
  await toggle()
  expect(root.label).toContain('newer · 8')
  expect(root.find('a')[3].label).toBe('newer')
  expect(updates()).toEqual(['other'])
  props.stats = { alpha: item(4, 2), beta: item(6, 6), other: breakdown('current') }
  await nextTick()
  expect(updates()).toEqual(['other'])
  expect(root.label).not.toContain('newer')
  expect(root.label).toContain('current · 8')
  expect(root.find('a')[3].props.href).toContain('account_id=current')
})

test.each([
  ['requests', 12345, 1, (12345).toLocaleString()],
  ['success', 2, 2, '6'],
  ['success_rate', 62.5, 1, '62.5%'],
  ['attempts', 15, 3, '15'],
  ['retry_rate', 37.5, 3, '37.5%'],
  ['first_byte_p50_ms', 875, 4, '0.88s'],
  ['latency_p95_ms', 2500, 5, '2.50s'],
  ['total_tokens', 1234567, 6, (1234567).toLocaleString()],
] as const)('refresh shows a standalone change to %s and its reset', async (key, value, col, expected) => {
  const { root, props } = mount()
  const row = root.find('tr')[1]
  const cell = row.find('td')[col]
  const initial = cell.label
  props.stats = { ...props.stats, other: { ...item(8, 8), [key]: value } }
  await nextTick()
  expect(cell.label).not.toBe(initial)
  expect(cell.label).toContain(expected)
  if (key === 'success') {
    const failed = row.find('a')[1]
    expect(failed.props['aria-label']).toContain('6 次未成功')
    expect(failed.props.class).toContain('text-rose-600')
  }
  props.stats.other = item(8, 8)
  await nextTick()
  expect(cell.label).toBe(initial)
})

test('existing anchors and handlers follow moving bounds even for unchanged summaries', async () => {
  const { root, props, router } = mount()
  const anchors = root.find('a')
  for (const [since, until] of [[1.5, 9], [1.5, 12.25], [3, 12.25], [3, 5]]) {
    props.stats = { alpha: item(3, 1), beta: item(6, 6), other: item(8, 8) }
    Object.assign(props, { since, until })
    await nextTick()
    const current = root.find('a')
    for (const [i, a] of anchors.entries()) {
      expect(current[i]).toBe(a)
      const query = router.resolve(String(a.props.href)).query
      expect(query.since).toBe(String(since))
      expect(query.until).toBe(String(until))
      expect(query.result).toBe(i % 2 ? 'failed' : undefined)
    }
    const failed = anchors[1]
    const event = new Event('click', { cancelable: true })
    await (failed.props.onClick as (event: Event) => Promise<unknown>)(event)
    expect(event.defaultPrevented).toBe(true)
    expect(router.currentRoute.value.fullPath).toBe(String(failed.props.href))
  }
})

test('summary totals can use the left gutter without changing the header or nested account column', async () => {
  const { root, props, toggle } = mount()
  const table = root.find('table')[0]
  const tokenHeader = table.find('th')[6]
  const summary = table.find('tbody')[0].find('tr')[0].find('td')[6]
  expect(tokenHeader.label.trim()).toBe('Token')
  expect(tokenHeader.props.class).not.toContain('md:pl-0')
  expect(summary.props.class).toContain('md:pl-0')
  expect(table.props.class).not.toContain('table-fixed')

  await toggle()
  const total = Number.MAX_SAFE_INTEGER
  const model = {
    ...item(8, 8), total_tokens: total,
    accounts: [{ ...item(7, 7), account_id: 'a', name: '账号', total_tokens: total - 1 }],
  }
  props.stats.other = model
  await nextTick()
  expect(summary.label).toContain(total.toLocaleString())
  const nested = table.find('table')[0].find('td')[4]
  expect(nested.props.class).not.toContain('md:pl-0')
  expect(nested.label).toBe((total - 1).toLocaleString())
})

const account = (id: string, name = id) => ({ ...item(8, 8), account_id: id, name })

test.each(['collapse', 'switch model', 'empty accounts'])('discard the old account table on %s', async change => {
  const { props, root, toggle, caches } = mount()
  const snapshot = { ...item(8, 8), accounts: [account('a'), account('b')] }
  const empty = { ...snapshot, accounts: [] }
  const beta = { ...item(6, 6), accounts: [account('c')] }
  props.stats = { ...props.stats, other: snapshot, beta }
  await toggle()
  const nested = () => root.find('table')[0].find('table')[0]
  const table = nested()
  expect(table.find('a').map(link => link.label)).toEqual(['a', 'b'])
  if (change === 'empty accounts') props.stats.other = empty
  else await toggle(change === 'switch model' ? 1 : 0)
  await nextTick()
  expect(nested()?.find('a').map(link => link.label)).toEqual(change === 'switch model' ? ['c'] : undefined)

  // Inspect every still mounted cache, including the parent fragment list.
  // Another visible table can legitimately have a header of its own.
  function retained(value: unknown, original: boolean): boolean {
    if (Array.isArray(value)) return value.some(item => retained(item, original))
    if (!isVNode(value)) return false
    for (let el = value.el; el; el = el.parent) if (el === table) return true
    // In development even a cached header can be cloned without an el.
    return (original && value.type === 'thead') || retained(value.children, original)
  }
  expect(caches.size).toBeGreaterThan(0)
  expect([...caches].some(([cache, name]) => retained(cache, name === 'other'))).toBe(false)

  if (change === 'empty accounts') props.stats.other = snapshot
  else await toggle()
  await nextTick()
  const headers = nested().find('th')
  expect(headers.map(h => h.label.trim())).toEqual(['最终服务账号', '调用', '成功率', '耗时 P95', 'Token'])
  expect(headers.map(h => String(h.props.class).includes('text-right'))).toEqual([false, true, true, true, true])
  expect(headers.every(h => h.props.scope === 'col')).toBe(true)
  expect(nested().find('a').map(link => link.label)).toEqual(['a', 'b'])
})

test('expanded account links skip rematching when snapshots, metrics or bounds change', async () => {
  const { props, root, toggle, router } = mount()
  const snapshot = () => ({ ...item(8, 8), accounts: [account('a'), account('b')] })
  props.stats.other = snapshot()
  await toggle()
  const table = () => root.find('table')[0].find('table')[0]
  const [a, b] = table().find('a')
  const resolve = spyOn(router, 'resolve')
  const createHref = spyOn(router.options.history, 'createHref')
  props.stats.other = snapshot()
  await nextTick()
  expect(resolve).not.toHaveBeenCalled()
  expect(createHref).not.toHaveBeenCalled()

  const changed = {
    ...snapshot(),
    accounts: [
      { ...account('b', '改名'), requests: 5, success_rate: 60, latency_p95_ms: 1250, total_tokens: 123456 },
      account('a'),
    ],
  }
  props.stats.other = changed
  await nextTick()
  expect(createHref).not.toHaveBeenCalled()
  expect(table().find('a')[0]).toBe(b)
  expect(table().find('tr')[1].find('td').map(cell => cell.label))
    .toEqual(['改名', '5', '60.0%', '1.25s', (123456).toLocaleString()])
  props.since = 0
  props.until = 12.875
  await nextTick()
  expect(resolve).not.toHaveBeenCalled()
  expect(table().find('a')[1]).toBe(a)
  expect(a.props.href).toBe('/requests?model=other&since=0&until=12.875&account_id=a')
  expect(b.props.href).toBe('/requests?model=other&since=0&until=12.875&account_id=b')

  const empty = { ...snapshot(), accounts: [] }
  props.stats.other = empty
  await nextTick()
  expect(table()).toBeUndefined()
  await toggle()
  props.stats.other = snapshot()
  props.until = 18
  await toggle()
  expect(table().find('a')[0].props.href).toBe('/requests?model=other&since=0&until=18&account_id=a')
})

test.each(['/console/', '/ui/#/admin', '/custom'])('expanded links and clicks retain both filters under %s', async base => {
  const { props, root, toggle, router } = mount(createPinia(), {
    history: createMemoryHistory(base),
    ...(base === '/custom' ? {
      stringifyQuery: (query: LocationQueryRaw) => stringifyQuery(Object.fromEntries(Object.entries(query).reverse())),
    } : {}),
  })
  const ids = ['未调度', '匿名', 'a /?+📌%2F#&model=other', 'other']
  const model = '🌐 ?+&account_id=x'
  Object.assign(props.stats, { [model]: { ...item(12, 12), accounts: ids.map(id => account(id, '同名')) } })
  await nextTick()
  await toggle()
  const links = root.find('table')[0].find('table')[0].find('a')
  expect(links).toHaveLength(ids.length)
  for (const [since, until] of [[1.5, undefined], [undefined, 8.25], [undefined, undefined], [3.25, 9]]) {
    Object.assign(props, { since, until })
    await nextTick()
    for (const [i, link] of links.entries()) {
      const id = ids[i]
      const query = {
        model,
        ...(since == null ? {} : { since: String(since) }),
        ...(until == null ? {} : { until: String(until) }),
        account_id: id === '未调度' ? '__unassigned__' : id,
      }
      expect(link.props['data-stats-link']).toBe('account:' + id)
      expect(link.props.href).toBe(router.resolve({ path: '/requests', query }).href)
      const click = async (init: object) => {
        const ev = Object.assign(new Event('click', { cancelable: true }), init)
        await (link.props.onClick as (event: Event) => Promise<unknown>)(ev)
        return ev.defaultPrevented
      }
      for (const mod of [{ ctrlKey: true }, { metaKey: true }, { shiftKey: true }, { altKey: true }, { button: 1 }]) {
        expect(await click(mod)).toBe(false)
      }
      expect(await click({ detail: 0 })).toBe(true)
      expect(router.currentRoute.value.href).toBe(String(link.props.href))
      expect(router.currentRoute.value.query).toEqual(query)
    }
  }
})

test('a growing model breakdown shares navigation and forgets removed account URLs', async () => {
  const { props, root, toggle, router, mounts } = mount()
  const show = async (ids: string[]) => {
    Object.assign(props.stats, { other: { ...item(8, 8), accounts: ids.map(id => account(id, '同名')) } })
    await nextTick()
    return root.find('table')[0].find('table')[0].find('a')
  }
  Object.assign(props.stats, { other: { ...item(8, 8), accounts: [account('first')] } })
  await toggle()
  const before = mounts()
  const create = spyOn(router.options.history, 'createHref')
  const ids = Array.from({ length: 64 }, (_, i) => 'id+' + i)
  const anchors = await show(ids)
  expect(anchors).toHaveLength(64)
  expect(anchors[42].props.href).toBe('/requests?model=other&since=3&until=5&account_id=id%2B42')
  expect(create).toHaveBeenCalledTimes(64)
  create.mockClear()
  const kept = await show([ids[42], ids[0]])
  expect(kept[0]).toBe(anchors[42])
  expect(create).not.toHaveBeenCalled()
  const latest = await show([ids[63], ids[0]])
  expect(latest[0]).not.toBe(kept[0])
  expect(latest[1]).toBe(anchors[0])
  expect(latest[0].props['data-stats-link']).toBe('account:id+63')
  expect(latest[0].props.href).toEndWith('=id%2B63')
  expect(create).toHaveBeenCalledTimes(1)
  expect(mounts()).toBe(before)
})

test.each([
  ['name', '改名', 0, '改名'],
  ['requests', 10, 1, '10'],
  ['success_rate', 0, 2, '0.0%'],
  ['latency_p95_ms', 0, 3, '0.00s'],
  ['total_tokens', 123456, 4, (123456).toLocaleString()],
] as const)('fixed model filters still refresh the account %s cell independently', async (key, value, col, expected) => {
  const { props, root, toggle, router } = mount()
  const row = account('same')
  const put = (data: typeof row) => Object.assign(props.stats, { other: { ...item(8, 8), accounts: [data] } })
  put(row)
  await toggle()
  const table = root.find('table')[0].find('table')[0]
  const cell = () => table.find('td')[col].label
  const before = cell()
  const [link] = table.find('a')
  const create = spyOn(router.options.history, 'createHref')
  put({ ...row, [key]: value })
  await nextTick()
  expect(cell()).toBe(expected)
  expect(cell()).not.toBe(before)
  put(row)
  await nextTick()
  expect(cell()).toBe(before)
  expect(table.find('a')[0]).toBe(link)
  expect(create).not.toHaveBeenCalled()
})

test.each(['', '/custom'])('a pending model account activation keeps its original filter on reorder (%s)', async base => {
  const { props, root, router, toggle } = mount(createPinia(), {
    history: createMemoryHistory(base),
    ...(base ? {
      stringifyQuery: (query: LocationQueryRaw) => stringifyQuery(Object.fromEntries(Object.entries(query).reverse())),
    } : {}),
  })
  const show = (ids: string[]) => Object.assign(props.stats, {
    other: { ...item(8, 8), accounts: ids.map(id => account(id, '同名')) },
  })
  show(['a', 'b'])
  await toggle()
  const table = root.find('table')[0].find('table')[0]
  const [a, b] = table.find('a')
  const first = a.props.href
  const entered = Promise.withResolvers<void>()
  const resume = Promise.withResolvers<void>()
  router.beforeEach(async () => { entered.resolve(); await resume.promise })
  const click = (node: Node, ctrlKey = false) => {
    const event = Object.assign(new Event('click', { cancelable: true }), { ctrlKey })
    const done = (node.props.onClick as (event: Event) => Promise<unknown>)(event)
    expect(event.defaultPrevented).toBe(!ctrlKey)
    return done
  }
  const pending = click(a)
  await entered.promise
  show(['b', 'a'])
  props.until = 8.125
  await nextTick()
  expect(table.find('a')[0]).toBe(b)
  expect(a.props.href).not.toBe(first)
  await click(b, true)
  resume.resolve()
  await pending
  expect(router.currentRoute.value.href).toBe(first)
  await click(b)
  expect(router.currentRoute.value.href).toBe(b.props.href)
  expect(router.currentRoute.value.query).toEqual({ model: 'other', since: '3', until: '8.125', account_id: 'b' })
})

test('extra summaries add native links without mounting components; filtered names lose their URLs', async () => {
  const { root, props, router, input, mounts, toggle } = mount()
  const before = mounts()
  const create = spyOn(router.options.history, 'createHref')
  const more = Array.from({ length: 64 }, (_, i) => ['extra+' + i, item(4, 3)])
  Object.assign(props.stats, Object.fromEntries(more))
  await nextTick()
  expect(mounts()).toBe(before)
  expect(create).toHaveBeenCalledTimes(128)
  const links = root.find('a')
  expect(links).toHaveLength(134)
  const target = links[4 + 2 * 42]
  expect(target.props.href).toBe('/requests?model=extra%2B42&since=3&until=5')
  create.mockClear()
  input.value = 'extra+42'
  input.dispatchEvent(new Event('input'))
  await nextTick()
  expect(root.find('a')[0]).toBe(target)
  expect(create).not.toHaveBeenCalled()
  input.value = ''
  input.dispatchEvent(new Event('input'))
  await nextTick()
  expect(root.find('a')[4 + 2 * 42]).toBe(target)
  expect(create).toHaveBeenCalledTimes(132)
  expect(mounts()).toBe(before)
  await toggle(2 + 42)
  expect(root.find('a')[6 + 2 * 42].props.href).toBe(target.props.href)
})

test.each(['', '/custom'])('pending failure link keeps its model on reorder and range change (%s)', async base => {
  const { root, router, props } = mount(createPinia(), {
    history: createMemoryHistory(base),
    ...(base ? {
      stringifyQuery: (query: LocationQueryRaw) => stringifyQuery(Object.fromEntries(Object.entries(query).reverse())),
    } : {}),
  })
  const [, failed, beta] = root.find('a')
  const original = failed.props.href
  const entered = Promise.withResolvers<void>()
  const resume = Promise.withResolvers<void>()
  router.beforeEach(async () => { entered.resolve(); await resume.promise })
  const click = (link: Node, ctrlKey = false) => {
    const event = Object.assign(new Event('click', { cancelable: true }), { ctrlKey })
    const done = (link.props.onClick as (event: Event) => Promise<unknown>)(event)
    expect(event.defaultPrevented).toBe(!ctrlKey)
    return done
  }
  const first = click(failed)
  await entered.promise
  props.stats = { ...props.stats, beta: item(10, 9) }
  props.until = 7
  await nextTick()
  expect(root.find('a')[0]).toBe(beta)
  expect(root.find('a')[3]).toBe(failed)
  expect(failed.props.href).not.toBe(original)
  await click(beta, true)
  resume.resolve()
  await first
  expect(router.currentRoute.value.href).toBe(original)
  await click(beta)
  expect(router.currentRoute.value.href).toBe(beta.props.href)
  expect(router.currentRoute.value.query).toEqual({ model: 'beta', since: '3', until: '7' })
})

test('same metrics in a replacement row cannot carry over expansion, labels, or keyboard targets', async () => {
  const { props, root, toggle, router } = mount()
  const details = (id: string) => ({ ...item(8, 8), accounts: [account(id)] })
  props.stats.other = details('id-A')
  await toggle()
  const old = root.find('a')[0]
  const { alpha, beta } = props.stats
  Object.assign(props, { stats: { alpha, beta, next: details('id-B') } })
  await nextTick()
  expect(root.label).not.toContain('id-A')
  expect(root.find('button')[0].props['aria-expanded']).toBe(false)
  const current = root.find('a')[0]
  expect(current).not.toBe(old)
  expect(current.props['aria-label']).toContain('next')
  await toggle()
  expect(root.find('a')[3].label).toBe('id-B')
  await (current.props.onClick as (event: Event) => Promise<unknown>)(new Event('click', { cancelable: true }))
  expect(router.currentRoute.value.query).toEqual({ model: 'next', since: '3', until: '5' })
})
