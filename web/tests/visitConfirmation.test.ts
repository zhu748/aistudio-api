import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { plugin } from 'bun'
import { createPinia, disposePinia } from 'pinia'
import { defineComponent, h, nextTick } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'
import { createMemoryHistory, createRouter } from 'vue-router'
import { useConfirm } from '../src/composables/useConfirm.ts'
import { useAccountsStore } from '../src/stores/accounts.ts'
import { useSystemStore } from '../src/stores/system.ts'
import { Node, renderer } from './dashboardRenderer.ts'

// Keep the actual callers, shared confirmation buttons and memory router. The
// modal's DOM/keyboard behaviour is exercised separately by modalLifecycle.
const files = {
  clear: 'views/RequestsView', reset: 'views/AccountsView', delete: 'components/accounts/AccountTable',
  dialog: 'components/ui/ConfirmDialog',
}
plugin({ name: 'visit-confirm', setup(build) {
  build.onLoad({ filter: /.*/, namespace: 'visit-confirm' }, async ({ path }) => {
    const filename = `${import.meta.dir}/../src/${files[path as keyof typeof files]}.vue`
    const { descriptor } = parse(await Bun.file(filename).text(), { filename })
    return { contents: compileScript(descriptor, { id: 'visit', inlineTemplate: path === 'dialog' }).content, loader: 'ts' }
  })
  build.onResolve({ filter: /^\./ }, ({ importer, path }) => {
    if (!importer.startsWith('visit-confirm:')) return
    const dir = files[importer.split(':')[1] as keyof typeof files].split('/').slice(0, -1).join('/')
    if (path.endsWith('.vue') && path !== './Button.vue') return { path, namespace: 'visit-confirm-child' }
    return { path: `${import.meta.dir}/../src/${dir}/${path.slice(2)}` }
  })
  build.onResolve({ filter: /^@\/.*\.vue$/ }, ({ importer, path }) =>
    importer.startsWith('visit-confirm:') ? { path, namespace: 'visit-confirm-child' } : undefined)
  build.onLoad({ filter: /.*/, namespace: 'visit-confirm-child' }, ({ path }) => {
    const child = path === './Modal.vue' ? defineComponent({
      props: ['modelValue', 'focusOwner', 'title'], setup(props, { slots }) {
        return () => h('dialog', { owner: props.focusOwner, title: props.title }, props.modelValue ? slots.footer?.() : [])
      },
    }) : () => null
    return { exports: { default: child }, loader: 'object' }
  })
} })
const { default: Dialog } = await import('visit-confirm:dialog')
type Action = 'clear' | 'reset' | 'delete'

afterEach(() => { mock.restore() })

async function mount(action: Action) {
  const { default: View } = await import('visit-confirm:' + action)
  const path = action === 'clear' ? '/requests' : '/accounts'
  const router = createRouter({ history: createMemoryHistory(), routes: [
    { name: 'view', path, component: {} }, { name: 'other', path: '/settings', component: {} },
  ] })
  for (const position of [1, 2, 3]) await router.push({ path: position === 2 ? '/settings' : path, state: { position } })
  const pinia = createPinia()
  const accounts = useAccountsStore(pinia)
  const system = useSystemStore(pinia)
  const row = { id: '1', name: 'Local', enabled: true, email: null, created_at: '', auth_user: '0',
    group: 'default', delete_revision: 'c'.repeat(32) }
  accounts.accounts = [row]
  accounts.listReady = true
  const write = mock(async () => {})
  accounts.deleteAccount = write
  system.clearCooldown = write
  system.clearRequestHistory = async () => { await write(); return true }
  spyOn(globalThis, 'fetch').mockImplementation(async () => Response.json({ items: [], total: 0, page: 1, page_size: 50 }))
  let page!: ReturnType<typeof View.setup>
  const root = new Node('root')
  const app = renderer.createApp({ setup() {
    page = View.setup({ accounts: [row], activeId: '' }, { expose() {}, emit() {} })
    return () => h(Dialog)
  } }).use(pinia).use(router)
  app.mount(root)
  const open = () => action === 'delete' ? page.handleDeleteAccount(row)
    : action === 'reset' ? page.handleClearAllCooldowns() : page.clear()
  const buttons = () => root.find('button')
  const accept = () => (buttons()[1]?.props.onClick as () => void)?.()
  function jump(delta: number) {
    return new Promise<void>(resolve => {
      const off = router.afterEach(() => { off(); resolve() })
      router.go(delta)
    })
  }
  return {
    path, router, open, buttons, accept, jump, write,
    title: () => root.find('dialog')[0].props.title,
    owner: () => root.find('dialog')[0].props.owner,
    stop() { app.unmount(); disposePinia(pinia) },
  }
}

for (const action of ['clear', 'reset', 'delete'] as const) {
  test(action + ': traversing between identical URLs retires only the outgoing confirmation', async () => {
    const ui = await mount(action)
    try {
      for (const delta of [-2, 2]) {
        const pending = ui.open()
        await nextTick()
        const owner = ui.owner()
        expect(ui.buttons()).toHaveLength(2)
        const [cancel, confirm] = ui.buttons()
        expect(cancel.label.trim()).toBe('取消')
        expect(confirm.label.trim()).toBe({ clear: '确认执行', reset: '确认重置', delete: '确认删除' }[action])
        expect(confirm.props.class).toContain(action === 'reset' ? 'bg-brand-600' : 'bg-rose-50')
        expect(ui.title()).toBe({ clear: '操作确认', reset: '重置全部 429 冷却锁定', delete: '删除子账号' }[action])
        await ui.jump(delta)
        await nextTick()
        expect(ui.buttons()).toHaveLength(0)
        expect(ui.owner()).not.toBe(owner)
        await pending
        expect(ui.write).not.toHaveBeenCalled()
      }
      const fresh = ui.open()
      await nextTick()
      ui.accept()
      await fresh
      expect(ui.write).toHaveBeenCalledTimes(1)
    } finally { ui.stop() }
  })

  test(action + ': same-position replace and rejected travel preserve the original decision', async () => {
    const ui = await mount(action)
    try {
      const pending = ui.open()
      await nextTick()
      const owner = ui.owner()
      await ui.router.replace({ path: ui.path, query: { q: 'new' }, state: { position: 3 } })
      const off = ui.router.beforeEach(() => false)
      const done = ui.jump(-2)
      expect(ui.router.options.history.state.position).toBe(1)
      ui.accept() // Not yet committed; cannot approve from a different position.
      await done
      off()
      expect(ui.router.options.history.state.position).toBe(3)
      expect(ui.write).not.toHaveBeenCalled()
      expect(ui.buttons()).toHaveLength(2)
      expect(ui.owner()).toBe(owner)
      ui.accept()
      await pending
      expect(ui.write).toHaveBeenCalledTimes(1)
    } finally { ui.stop() }
  })

  test(action + ': a submitted action survives travel without a second submission', async () => {
    const ui = await mount(action)
    let finish!: () => void
    ui.write.mockImplementationOnce(() => new Promise<void>(resolve => { finish = resolve }))
    try {
      const pending = ui.open()
      await nextTick()
      ui.accept()
      await ui.jump(-2)
      expect(ui.write).toHaveBeenCalledTimes(1)
      expect(ui.buttons()).toHaveLength(0)
      finish()
      await pending
      expect(ui.write).toHaveBeenCalledTimes(1)
    } finally { ui.stop() }
  })
}

test('a replacement layout confirmation keeps its own lifetime across travel', async () => {
  const ui = await mount('clear')
  try {
    const replaced = ui.open()
    const layout = useConfirm().confirm('leave session')
    await replaced
    await ui.jump(-2)
    expect(ui.buttons()).toHaveLength(2)
    ui.accept()
    expect(await layout).toBe(true)
    expect(ui.write).not.toHaveBeenCalled()
  } finally { ui.stop() }
})
