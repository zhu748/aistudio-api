import { expect, test } from 'bun:test'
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
    expect(all.label).toBe('全部 (0)')
    expect(added.label).toBe('新增')
    expect(all.props.class).not.toBe(added.props.class)
    ;(added.props.onClick as () => void)()
    await nextTick()
    expect(all.label).toBe('全部0')
    expect(all.props).toMatchObject({ class: 'item other', 'aria-pressed': false })
    expect(added.props).toMatchObject({ class: 'item chosen', 'aria-pressed': true })
  } finally { app.unmount() }
})
