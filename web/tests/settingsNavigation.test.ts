import { afterEach, expect, spyOn, test } from 'bun:test'
import { plugin } from 'bun'
import { createPinia } from 'pinia'
import { createRenderer, h, nextTick } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'
import { systemApi } from '../src/api/system.ts'

// Compile the real settings view, but use inert child cards to avoid any external reads.
plugin({ name: 'settings-nav-fixture', setup(build) {
  build.onResolve({ filter: /\.vue$/ }, ({ importer, path }) =>
    importer.endsWith('/SettingsView.vue') ? { path, namespace: 'settings-nav-card' } : undefined)
  build.onLoad({ filter: /.*/, namespace: 'settings-nav-card' }, ({ path }) => ({
    loader: 'object',
    exports: { default: { render: () => h('section', { 'data-card': path.split('/').at(-1) }) } },
  }))
  build.onLoad({ filter: /\/SettingsView\.vue$/ }, async ({ path }) => {
    const { descriptor } = parse(await Bun.file(path).text(), { filename: path })
    return { contents: compileScript(descriptor, { id: 'settings-nav', inlineTemplate: true }).content, loader: 'ts' }
  })
} })

const { default: Page } = await import('../src/views/SettingsView.vue')

class Host {
  parent: Host | null = null
  children: Host[] = []
  props: Record<string, unknown> = {}
  style = { display: '' }
  constructor(readonly tag: string, private focused: (el: Host) => void) {}
  top = 0
  getBoundingClientRect() { return { top: this.top } }
  scrollIntoView() { this.top = 0 }
  focus() {
    this.focused(this)
    this.fire('onFocus', new Event('focus'))
  }

  find(predicate: (node: Host) => boolean): Host | undefined {
    if (predicate(this)) return this
    for (const child of this.children) {
      const found = child.find(predicate)
      if (found) return found
    }
  }

  querySelector(selector: string) {
    return this.find(node => selector === `#${node.props.id}`)
  }

  contains(other: Host | null) {
    return !!this.find(node => node === other)
  }

  fire(name: string, event?: unknown) {
    const handler = this.props[name]
    if (typeof handler !== 'function') throw new Error(`Missing ${name} on ${this.tag}`)
    return handler(event)
  }
}

function remove(child: Host) {
  if (!child.parent) return
  const { children } = child.parent
  children.splice(children.indexOf(child), 1)
  child.parent = null
}

let unmount: (() => void) | undefined
let restore: (() => void) | undefined
afterEach(() => { unmount?.(); restore?.() })

async function mount() {
  let currentFocus: Host | undefined
  const node = (tag = '') => new Host(tag, el => { currentFocus = el })
  const root = node('root')
  const renderer = createRenderer<Host, Host>({
    createElement: node,
    createText: () => node(),
    createComment: () => node(),
    insert(child, parent, before) {
      remove(child)
      parent.children.splice(before ? parent.children.indexOf(before) : parent.children.length, 0, child)
      child.parent = parent
    },
    remove,
    patchProp(el, key, _prev, value) { el.props[key] = value },
    setText() {},
    setElementText() {},
    parentNode: el => el.parent,
    nextSibling: el => el.parent?.children[el.parent.children.indexOf(el) + 1] ?? null,
  })
  const read = spyOn(systemApi, 'getConfig').mockResolvedValue({
    port: 8080, auth_enabled: true, proxy_configured: false, yaml_content: '', yaml_revision: null,
  })
  restore = () => read.mockRestore()
  const app = renderer.createApp(Page)
  app.use(createPinia())
  app.mount(root)
  unmount = () => app.unmount()
  await Promise.resolve()
  await nextTick()

  const tab = (key: string) => root.querySelector(`#settings-tab-${key}`)!
  const panel = (key: string) => root.querySelector(`#settings-panel-${key}`)!
  const findCard = (name: string) => root.find(el => el.props['data-card'] === `${name}.vue`)
  const keydown = async (target: Host, key: string) => {
    let prevented = false
    target.fire('onKeydown', { key, preventDefault() { prevented = true } })
    await nextTick()
    expect(prevented).toBeTrue()
  }
  return { root, tab, panel, findCard, keydown, read, focus: () => currentFocus }
}

test('manually activated tabs move focus without mounting; focus returns to selected tab stop on exit', async () => {
  const { root, tab, panel, findCard, keydown, focus, read } = await mount()
  const general = tab('general'), transport = tab('transport'), models = tab('models')
  expect(general.props['aria-selected']).toBeTrue()
  expect(general.props['aria-controls']).toBe(panel('general').props.id)
  expect(panel('transport').props['aria-labelledby']).toBe(transport.props.id)
  expect(findCard('KeepaliveCard')).toBeUndefined()

  general.focus()
  await keydown(general, 'ArrowRight')
  expect(focus()?.props.id).toBe(transport.props.id)
  expect(transport.props.tabindex).toBe(0)
  expect(general.props['aria-selected']).toBeTrue()
  expect(findCard('KeepaliveCard')).toBeUndefined()

  await keydown(transport, 'End')
  expect(focus()?.props.id).toBe(models.props.id)
  const tablist = root.find(el => el.props.role === 'tablist')!
  tablist.fire('onFocusout', { relatedTarget: null })
  await nextTick()
  expect(models.props.tabindex).toBe(-1)
  expect(general.props.tabindex).toBe(0)
  expect(read).toHaveBeenCalledTimes(1)
})

test('visited settings cards remain mounted across switches except the online update panel', async () => {
  const { tab, findCard, panel } = await mount()
  const initial = findCard('LogConfigCard')
  expect(initial).toBeDefined()

  const content = panel('general').parent!
  content.top = -300
  tab('transport').fire('onClick')
  await nextTick()
  expect(content.top).toBe(0)
  const transport = findCard('KeepaliveCard')
  expect(transport).toBeDefined()
  expect(findCard('LogConfigCard') === initial).toBeTrue()
  expect(panel('general').style.display).toBe('none')
  expect(panel('transport').style.display).not.toBe('none')

  tab('updates').fire('onClick')
  await nextTick()
  expect(findCard('OnlineUpdate')).toBeDefined()
  tab('transport').fire('onClick')
  await nextTick()
  expect(findCard('KeepaliveCard') === transport).toBeTrue()
  expect(findCard('OnlineUpdate')).toBeUndefined()
})
