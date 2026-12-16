import { expect, spyOn, test } from 'bun:test'
import { h, isVNode, nextTick, shallowRef } from 'vue'
import { Node, renderer } from './dashboardRenderer.ts'

const { default: Results } = await import('../src/components/logs/RequestHistoryResults.vue')

async function layout(wide: boolean, run: (ctx: ReturnType<typeof fixture>) => Promise<void>) {
  const ctx = fixture(wide)
  const saved = Object.entries(ctx.globals).map(([k, value]) => {
    const descriptor = Object.getOwnPropertyDescriptor(globalThis, k)
    Object.defineProperty(globalThis, k, { configurable: true, value })
    return [k, descriptor] as const
  })
  try {
    ctx.app.mount(ctx.root)
    await run(ctx)
  } finally {
    ctx.app.unmount()
    for (const [key, descriptor] of saved) {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor)
      else Reflect.deleteProperty(globalThis, key)
    }
  }
  expect(ctx.remove).toHaveBeenCalledTimes(1)
  expect(ctx.observers.every(o => !o.target)).toBe(true)
  expect(ctx.added.mock.calls.every(([, , options]) => typeof options === 'object' && options.signal?.aborted)).toBe(true)
}

function fixture(wide: boolean) {
  const media = Object.assign(new EventTarget(), { matches: wide })
  const remove = spyOn(media, 'removeEventListener')
  const root = new Node('root')
  const actions = () => root.find('button')
  const focus: { id: string; preventScroll: boolean }[] = []
  const observers: Observer[] = []
  class Observer {
    target?: Action
    queued: { intersectionRatio: number }[] = []
    constructor(readonly deliver: (entries: { intersectionRatio: number }[]) => void, readonly options: object) {}
    observe(target: Action) { this.target = target; observers.push(this) }
    takeRecords() { return this.queued.splice(0) }
    disconnect() { this.target = undefined }
    report(intersectionRatio: number) { this.deliver([{ intersectionRatio }]) }
  }
  const reduced = { matches: false }
  const finished: string[] = []
  class Transition {
    constructor(readonly transitionProperty: string, readonly box: string) {}
    finish() { finished.push(this.box + ' ' + this.transitionProperty) }
  }
  const box = (name: string) => ({
    getAnimations: () => [new Transition('padding-left', name), new Transition('opacity', name),
      { transitionProperty: 'padding-left', finish() { finished.push('not CSS') } }],
  })
  class Action {
    measures = 0
    scrolls: object[] = []
    scrollIntoView(options: object) { this.scrolls.push(options) }
    constructor(readonly id: string) {}
    focus({ preventScroll = false } = {}) {
      focus.push({ id: this.id, preventScroll })
      doc.activeElement = this
    }
    closest(selector: string) {
      return selector === 'main' ? { ...box('inner'), parentElement: box('outer') } : null
    }
    matches(s: string) { return s === ':focus' && doc.activeElement === this }
    getBoundingClientRect() { this.measures++; return { left: 10, top: 80, width: 80, height: 20 } }
    contains(node: unknown) { return node === this }
  }
  const doc = {
    body: {}, activeElement: {} as object, hit: true, hidden: false,
    getElementById: (id: string) => actions().some(b => b.props.id === id) ? new Action(id) : null,
    querySelector: () => ({ getBoundingClientRect: () => ({ bottom: 77 }) }),
    elementFromPoint: () => doc.hit ? doc.activeElement : null,
  }
  const viewport = { scale: 1 }
  const win = Object.assign(new EventTarget(), {
    matchMedia: (q: string) => q.includes('prefers-reduced-motion') ? reduced : media,
    IntersectionObserver: Observer, visualViewport: viewport, innerWidth: 900,
  })
  const added = spyOn(win, 'addEventListener')
  function resize(width: number) {
    win.innerWidth = width
    win.dispatchEvent(new Event('resize'))
  }
  const globals = {
    document: doc, HTMLButtonElement: Action, IntersectionObserver: Observer, CSSTransition: Transition,
    window: win,
  }
  const rows = shallowRef(['A', 'B'].map(request_id => ({ request_id, result: 'success', started_at: 1 })))
  const results = shallowRef<InstanceType<typeof Results>>()
  const opened: string[] = []
  const app = renderer.createApp({ render: () => h(Results, {
    ref: results, rows: rows.value, confirmedEmpty: false, showingSnapshot: false, loading: false,
    onShow: (row: typeof rows.value[number]) => opened.push(row.request_id),
  }) })
  const region = () => root.find('div').find(node => node.find('button').length)!.props
  function hold(index: number) {
    const target = new Action(String(actions()[index].props.id))
    doc.activeElement = target
    ;(region().onFocusin as (e: object) => void)?.({ target })
    return target
  }
  async function cross(next = doc.body) {
    media.matches = !media.matches
    media.dispatchEvent(new Event('change'))
    // Removing the focused node normally resets focus to the document.
    doc.activeElement = next
    await nextTick(); await nextTick()
  }
  return {
    rows, cache: () => results.value!.$.renderCache,
    root, app, remove, actions, focus, opened, region, doc, hold, cross, observers, globals,
    finished, reduced, media, viewport, resize, added, win,
  }
}

test('only the visible layout mounts row actions, retaining one focus target per request', async () => {
  await layout(true, async ({ root, actions, focus, opened, hold, cross }) => {
    expect(actions()).toHaveLength(2)
    const ids = actions().map(b => String(b.props.id))
    expect(new Set(ids).size).toBe(2)
    for (const matches of [false, true]) {
      hold(1)
      await cross()
      expect(root.find('table')).toHaveLength(matches ? 1 : 0)
      expect(actions().map(b => b.props.id)).toEqual(ids)
      const click = actions()[1].props.onClick as () => void
      click()
    }
    expect(focus).toEqual([ids[1], ids[1]].map(id => ({ id, preventScroll: false })))
    expect(opened).toEqual(['B', 'B'])
  })
})

for (const wide of [true, false]) {
  const from = wide ? 'table' : 'cards'
  for (const ratio of [0, 0.49, 0.5, 1]) {
    test(from + ': use prior visibility even if resizing changes the old hit area (' + ratio + ')', async () => {
      await layout(wide, async ({ doc, hold, observers, cross, focus }) => {
        const { id } = hold(1)
        observers[0]?.report(ratio)
        doc.hit = ratio < 0.5
        await cross()
        expect(focus).toEqual([{ id, preventScroll: ratio < 0.5 }])
      })
    })
  }
  test(from + ': a pending observation wins over the last visible frame', async () => {
    await layout(wide, async ({ hold, observers, cross, focus }) => {
      const { id } = hold(0)
      observers[0]?.report(1)
      observers[0]?.queued.push({ intersectionRatio: 0 })
      await cross()
      expect(focus).toEqual([{ id, preventScroll: true }])
    })
  })
  test(from + ': use current hit before the first observation', async () => {
    await layout(wide, async ({ hold, doc, cross, focus }) => {
      const { id } = hold(1)
      doc.hit = false
      await cross()
      expect(focus).toEqual([{ id, preventScroll: true }])
    })
  })
  test(from + ': do not steal focus back from another control during the patch', async () => {
    await layout(wide, async ({ hold, cross, focus }) => {
      hold(0)
      await cross({ id: 'editor' })
      expect(focus).toEqual([])
    })
  })
}

test('only the current action is observed; ignore callbacks after blur and release on unmount', async () => {
  await layout(true, async ({ hold, observers, cross, focus, region }) => {
    const first = hold(0)
    expect(observers[0]?.target).toBe(first)
    expect(observers[0].options).toEqual({ rootMargin: '-77px 0px 0px', threshold: 0.5 })
    ;(region().onFocusout as () => void)()
    expect(observers[0].target).toBeUndefined()
    const { id } = hold(1)
    observers[1].report(0)
    observers[0].report(1)
    await cross()
    expect(focus).toEqual([{ id, preventScroll: true }])
    expect(observers[1].target).toBeUndefined()
    hold(1)
  })
})

for (const pref of [true, false]) {
  test('only finish CSS padding transitions for a visible reduced-motion handoff: ' + pref, async () => {
    await layout(true, async ({ hold, observers, cross, finished, reduced }) => {
      reduced.matches = pref
      hold(0)
      observers[0]?.report(0)
      await cross()
      expect(finished).toEqual([])
      hold(1)
      observers[1]?.report(1)
      await cross()
      expect(finished).toEqual(pref ? ['outer padding-left', 'inner padding-left'] : [])
    })
  })
}

for (const wide of [true, false]) {
  const from = wide ? 'table' : 'cards'
  test(from + ': expose the same action only if resizing took its center offscreen', async () => {
    await layout(wide, async ({ hold, observers, resize, doc, focus }) => {
      const button = hold(1)
      observers[0].report(0.5)
      resize(900) // only the height changed
      expect(button.measures).toBe(0)
      resize(800)
      expect(button.scrolls).toEqual([]) // native anchoring worked
      doc.hit = false
      resize(700)
      expect(button.scrolls).toEqual([{ block: 'nearest', inline: 'nearest' }])
      expect(doc.activeElement).toBe(button)
      expect(focus).toEqual([])
    })
  })

  test(from + ': respect a scroll away, including an undelivered observation', async () => {
    await layout(wide, async ({ hold, observers, resize, doc }) => {
      const button = hold(0)
      doc.hit = false
      resize(850) // unknown visibility
      observers[0].report(1)
      observers[0].queued.push({ intersectionRatio: 0.49 })
      resize(800)
      resize(700)
      expect(button.measures).toBe(0)
      expect(button.scrolls).toEqual([])
      observers[0].report(1)
      resize(750)
      expect(button.scrolls).toHaveLength(1)
    })
  })

  test(from + ': ignore a resize during zoom, blur, hidden state or a pending layout change', async () => {
    await layout(wide, async ({ hold, observers, resize, doc, media, viewport }) => {
      const button = hold(0)
      observers[0].report(1)
      doc.hit = false
      viewport.scale = 1.5
      resize(800)
      viewport.scale = 1
      doc.activeElement = doc.body
      resize(700)
      doc.activeElement = button
      doc.hidden = true
      resize(600)
      doc.hidden = false
      media.matches = !wide
      resize(500)
      expect(button.scrolls).toEqual([])
      expect(button.measures).toBe(0)
    })
  })

  test(from + ': only the current action responds, never after focusout', async () => {
    await layout(wide, async ({ hold, observers, resize, doc, region }) => {
      const button = hold(0)
      observers[0].report(1)
      const next = hold(1)
      observers[1].report(1)
      doc.hit = false
      resize(700)
      ;(region().onFocusout as () => void)()
      resize(600)
      expect(button.scrolls).toEqual([])
      expect(next.scrolls).toHaveLength(1)
    })
  })
}

for (const event of ['wheel', 'pointerdown', 'keydown']) {
  test(event + ': yield immediately, without waiting for visibility to change', async () => {
    await layout(true, async ({ hold, observers, resize, doc, win }) => {
      const button = hold(0)
      observers[0].report(1)
      win.dispatchEvent(new Event(event))
      doc.hit = false
      resize(800)
      expect(button.measures).toBe(0)
      expect(button.scrolls).toEqual([])
      const next = hold(1)
      observers[1].report(1)
      resize(700)
      expect(next.scrolls).toHaveLength(1)
    })
  })
}

test('yielding same-layout correction does not discard visibility at the breakpoint', async () => {
  await layout(false, async ({ hold, observers, cross, win, focus }) => {
    const { id } = hold(1)
    observers[0].report(1)
    win.dispatchEvent(new Event('wheel'))
    observers[0].report(0)
    await cross()
    expect(focus).toEqual([{ id, preventScroll: true }])
  })
})

test('finish only the reduced-motion padding on a visible width change', async () => {
  await layout(false, async ({ hold, observers, resize, reduced, finished }) => {
    reduced.matches = true
    hold(1)
    observers[0].report(0)
    resize(800)
    expect(finished).toEqual([])
    observers[0].report(1)
    resize(700)
    expect(finished).toEqual(['outer padding-left', 'inner padding-left'])
  })
})

test('passing focus and a non-visible action do not arm window listeners', async () => {
  await layout(false, async ({ hold, observers, added, win }) => {
    hold(0)
    hold(1)
    observers[0].report(1) // detached
    observers[1].report(0)
    expect(added.mock.calls).toHaveLength(0)
    observers[1].report(1)
    const count = added.mock.calls.length
    expect(count).toBeGreaterThan(0)
    win.dispatchEvent(new Event('wheel'))
    observers[1].report(0)
    observers[1].report(1)
    expect(added.mock.calls).toHaveLength(count)
  })
})

// A detached table can be absent from the rendered tree and still reachable
// from a cached descendant. Inspect static vnodes, not the timing of GC.
function holdsTable(item: unknown, table: Node): boolean {
  if (Array.isArray(item)) return item.some(child => holdsTable(child, table))
  if (!isVNode(item)) return false
  for (let el = item.el; el instanceof Node; el = el.parent) {
    if (el === table) return true
  }
  return holdsTable(item.children, table)
}

for (const change of ['empty', 'cards']) {
  test('discard the detached table when showing ' + change, async () => {
    await layout(true, async ({ rows, root, cache, cross, actions }) => {
      const page = rows.value
      for (let i = 0; i < 2; i++) {
        const table = root.find('table')[0]
        expect(table.find('th').map(node => [node.label.trim(), node.props.scope])).toEqual(
          ['时间 / 请求 ID', '模型 / 协议', '账号', '结果 / HTTP', '首包 / 总耗时', '尝试 / Token', '操作']
            .map(label => [label, 'col']),
        )
        if (change === 'cards') await cross()
        else rows.value = []
        await nextTick()
        expect(root.find('table')).toHaveLength(0)
        expect(actions()).toHaveLength(change === 'cards' ? 2 : 0)
        // Dev clones static children. Production can share them, leaving
        // a cached child's el pointing back to the discarded table.
        expect(holdsTable(cache(), table)).toBe(false)
        expect(cache().some(node => isVNode(node) && node.type === 'thead')).toBe(false)

        if (change === 'cards') await cross()
        else rows.value = page
        await nextTick()
        expect(actions()).toHaveLength(2)
      }
    })
  })
}
