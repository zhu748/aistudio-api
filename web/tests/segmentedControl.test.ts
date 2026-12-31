import { expect, test } from 'bun:test'
import { createPinia } from 'pinia'
import { h, nextTick, ref } from 'vue'
import { Node, renderer } from './dashboardRenderer.ts'

const { default: Control } = await import('../src/components/ui/SegmentedControl.vue')

test('segmented filters keep zero distinct from unknown and style the selected value after a click', async () => {
  const root = new Node('root'), selected = ref('all')
  const options = [{ value: 'all', label: '全部', count: 0 }, { value: 'new', label: '新增' }]
  const app = renderer.createApp(() => h(Control, {
    options, modelValue: selected.value, 'onUpdate:modelValue': (value: string) => { selected.value = value },
    ...(selected.value === 'new' && { countStyle: 'muted' as const, itemClass: 'item', activeClass: 'chosen', idleClass: 'other' }),
  }))
  app.mount(root)
  try {
    const [all, added] = root.find('button')
    expect([all.label, added.label]).toEqual(['全部 (0)', '新增'])
    expect(all.props.class).not.toBe(added.props.class)
    ;(added.props.onClick as () => void)()
    await nextTick()
    expect(all.label).toBe('全部0')
    expect(all.props).toMatchObject({ class: 'item other', 'aria-pressed': false })
    expect(added.props).toMatchObject({ class: 'item chosen', 'aria-pressed': true })
  } finally { app.unmount() }
})

test('dashboard examples expose the active protocol and detach cleanly when replaced by text', async () => {
  const { default: Examples } = await import('../src/components/dashboard/QuickApiExamples.vue')
  const root = new Node('root'), busy = ref(false)
  const app = renderer.createApp(() => h('div', busy.value ? 'waiting' : [h(Examples)])).use(createPinia())
  app.mount(root)
  try {
    const original = root.children[0].children[0], buttons = root.find('button').slice(0, 3)
    const selection = () => buttons.map(button => button.props['aria-pressed'])
    expect(selection()).toEqual([true, false, false])
    ;(buttons[2].props.onClick as () => void)()
    await nextTick()
    expect(selection()).toEqual([false, false, true])
    expect(root.find('code')[0].label).toContain('/v1/messages')
    expect(original.parent).not.toBeNull()
    busy.value = true
    await nextTick()
    expect(root.label).toBe('waiting')
    expect(root.find('button')).toEqual([])
    expect(original.parent).toBeNull()
  } finally { app.unmount() }
})
