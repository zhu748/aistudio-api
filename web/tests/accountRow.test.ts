import { expect, spyOn, test } from 'bun:test'
import { createPinia, disposePinia } from 'pinia'
import { h, nextTick, reactive } from 'vue'
import { createMemoryHistory, createRouter, stringifyQuery, type LocationQueryRaw } from 'vue-router'
import { Node, renderer } from './dashboardRenderer.ts'
import { useAccountsStore } from '../src/stores/accounts.ts'
import { useSystemStore } from '../src/stores/system.ts'
import { systemApi } from '../src/api/system.ts'

const { default: Row } = await import('../src/components/accounts/AccountRow.vue')
const titles = [
  '编辑备注名称与独立代理', '点击修改所属分组', '展开/收起各模型今日配额明细',
  '探测真实邮箱与订阅等级', '删除此子账号',
]

function mount(base = '') {
  const router = createRouter({
    history: createMemoryHistory(base),
    routes: [{ path: '/requests', component: {} }],
    ...(base === '/custom' ? {
      stringifyQuery: (query: LocationQueryRaw) => stringifyQuery(Object.fromEntries(Object.entries(query).reverse())),
    } : {}),
  })
  const pinia = createPinia()
  const store = useAccountsStore(pinia)
  const root = new Node('root')
  const events: string[] = []
  const account = reactive({ id: 'one', name: 'Alpha', group: 'A', auth_user: '0', enabled: false })
  const app = renderer.createApp({ render: () => h(Row, {
    account, active: false,
    onEditName: () => events.push('edit'), onEditGroup: () => events.push('group'),
    onToggleQuota: () => events.push('quota'), onDelete: () => events.push('delete'),
  }) }).use(pinia).use(router)
  app.mount(root)
  const controls = () => titles.map(title => root.find('button').find(node => node.props.title === title)!)
  return { store, router, root, events, account, controls, stop() { app.unmount(); disposePinia(pinia) } }
}

test('each permanent row action has a distinct, single-path decorative icon and a separate name', () => {
  const { controls, stop } = mount()
  try {
    const paths = controls().map(button => {
      expect(button.props['aria-label'] || button.label.trim()).toBeTruthy()
      const [icon] = button.find('svg')
      expect(icon.props['aria-hidden']).toBe('true')
      expect(icon.props.viewBox).toBe('0 0 24 24')
      expect(icon.children).toHaveLength(1)
      expect(icon.children[0].tag).toBe('path')
      expect(icon.children[0].props.d).toBeTruthy()
      return icon.children[0].props.d
    })
    expect(new Set(paths).size).toBe(titles.length)
  } finally { stop() }
})

test('row actions keep their buttons across updates and still toggle the quota panel', async () => {
  const { controls, account, store, root, events, stop } = mount()
  try {
    const buttons = controls()
    const [edit, group, quota, probe, remove] = buttons
    const click = (button: Node) => (button.props.onClick as () => void)()
    click(edit)
    click(group)
    click(quota)
    account.group = 'B'
    store.batchAction = 'probe'
    await nextTick()
    expect(group.label).toBe('B')
    expect(probe.props.disabled).toBe(true)
    expect(quota.props['aria-expanded']).toBe(true)
    expect(root.label).toContain('模型用量暂不可用')
    expect(controls().every((button, i) => button === buttons[i])).toBe(true)
    click(quota)
    click(remove)
    await nextTick()
    expect(quota.props['aria-expanded']).toBe(false)
    expect(root.label).not.toContain('模型用量暂不可用')
    expect(events).toEqual(['edit', 'group', 'quota', 'quota', 'delete'])
  } finally { stop() }
})

test('row counters distinguish unavailable, zero and positive totals and clear stale 429 emphasis', async () => {
  const { root, account, stop } = mount()
  try {
    const stat = (prefix: string) => root.find('span').find(node => node.label.trim().startsWith(prefix))!
    const check = (success: string, limited: string, color: string) => {
      expect(stat('成功').label.trim()).toBe('成功 ' + success)
      expect(stat('成功').props.class).toContain('text-emerald-700')
      const badge = stat('429:')
      expect(badge.label.trim()).toBe('429: ' + limited)
      expect(badge.props.class).toContain(color)
    }
    check('—', '—', 'text-slate-600')
    Object.assign(account, { success: 0, rate_limited: 3 })
    await nextTick()
    check('0', '3', 'text-amber-700')
    Object.assign(account, { success: 17, rate_limited: 0 })
    await nextTick()
    check('17', '0', 'text-slate-600')
    expect(stat('429:').props.class).not.toContain('text-amber-700')
  } finally { stop() }
})

test('a summary can restore account readiness but cannot certify old model data', async () => {
  const { root, account, controls, stop } = mount()
  const system = useSystemStore()
  const full = spyOn(systemApi, 'getRotation').mockResolvedValue({ enabled: true, mode: '', accounts: {} })
  const summary = spyOn(systemApi, 'getRotationSummary').mockResolvedValue({ enabled: true, mode: '', accounts: {} })
  try {
    Object.assign(account, { enabled: true, model_requests: { fixture: 2 } })
    const quota = controls()[2]
    const expand = quota.props.onClick as () => void
    expand()
    await nextTick()
    const ready = () => root.label.match(/就绪/g)?.length ?? 0
    expect(ready()).toBe(2)
    full.mockRejectedValueOnce(new Error('unavailable'))
    expect(await system.fetchRotation()).toBe(false)
    expect(ready()).toBe(0)
    expect(root.label).toContain('未知')
    expect(root.label).toContain('fixture')
    expect(await system.fetchRotationSummary()).toBe(true)
    expect(ready()).toBe(1)
    expect(root.label).toContain('未知')
    expect(await system.fetchRotation()).toBe(true)
    expect(ready()).toBe(2)
    expect(root.label).not.toContain('未知')
    expect(controls()[2]).toBe(quota)
  } finally { full.mockRestore(); summary.mockRestore(); stop() }
})

const models = ['models/简 + /?&=%#^|{}[`]"\t', 'x&result=failed', '🌐 e\u0301', 'a%2Fb']
function populate(account: { id: string }) {
  Object.assign(account, {
    id: '账号 + # /%',
    model_requests: Object.fromEntries([...models, 'no-detail'].map(model => [model, 1])),
    today_models: Object.fromEntries(models.map(model => [model, { success: 1, configured_quota: 10 }])),
  })
}

test('mounting and refreshing quota counts do not match /requests for every model', async () => {
  const { root, account, controls, router, stop } = mount()
  const resolve = spyOn(router, 'resolve')
  try {
    populate(account)
    const expand = controls()[2].props.onClick as () => void
    expand()
    await nextTick()
    const links = root.find('a')
    expect(links).toHaveLength(models.length)
    expect(resolve).not.toHaveBeenCalled()
    Object.assign(account, { model_requests: Object.fromEntries(models.map(model => [model, 7])) })
    await nextTick()
    expect(root.label).toContain('调度调用 7')
    expect(root.find('a').every((link, i) => link === links[i])).toBe(true)
    expect(resolve).not.toHaveBeenCalled()
  } finally { resolve.mockRestore(); stop() }
})

test.each(['/console/', '/ui/#/admin', '/custom'])('quota href and successive clicks use the current model and account under %s', async base => {
  const { root, account, controls, router, stop } = mount(base)
  try {
    populate(account)
    const expand = controls()[2].props.onClick as () => void
    expand()
    await nextTick()
    for (const id of [account.id, 'next + &']) {
      account.id = id
      await nextTick()
      const links = root.find('a')
      expect(links).toHaveLength(models.length)
      for (const [i, link] of links.entries()) {
        const query = { model: models[i], account_id: id }
        expect(link.props.href).toBe(router.resolve({ path: '/requests', query }).href)
        const click = link.props.onClick as (event: object) => Promise<unknown>
        const before = router.currentRoute.value
        for (const event of [{ ctrlKey: true }, { metaKey: true }, { altKey: true }, { shiftKey: true },
          { button: 1 }, { defaultPrevented: true }, { currentTarget: { getAttribute: () => '_blank' } }]) {
          await click({ ...event, preventDefault() { throw new Error('native click intercepted') } })
          expect(router.currentRoute.value).toBe(before)
        }
        let prevented = false
        await click({ button: 0, preventDefault() { prevented = true } })
        expect(prevented).toBe(true)
        expect(router.currentRoute.value.path).toBe('/requests')
        expect(router.currentRoute.value.query).toEqual(query)
      }
    }
  } finally { stop() }
})

test('the directory reading marker covers the account identity but not its expanded quota', async () => {
  const { root, account, controls, stop } = mount()
  try {
    const card = root.find('div')[0]
    const summary = card.find('div')[0]
    expect(String(summary.props.class).split(' ')).toContain('account-summary')
    expect(summary.find('button').some(b => b.props.id === 'account-detail-' + account.id)).toBe(true)
    const expand = controls()[2].props.onClick as () => void
    expand()
    await nextTick()
    expect(card.find('div')[0]).toBe(summary)
    expect(card.label).toContain('模型用量暂不可用')
    expect(summary.label).not.toContain('模型用量暂不可用')
  } finally { stop() }
})
