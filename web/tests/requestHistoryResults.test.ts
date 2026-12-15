import { expect, spyOn, test } from 'bun:test'
import { h, nextTick } from 'vue'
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
    constructor(readonly id: string) {}
    focus({ preventScroll = false } = {}) {
      focus.push({ id: this.id, preventScroll })
      doc.activeElement = this
    }
    closest(selector: string) {
      return selector === 'main' ? { ...box('inner'), parentElement: box('outer') } : null
    }
    matches(s: string) { return s === ':focus' && doc.activeElement === this }
    getBoundingClientRect() { return { left: 10, top: 80, width: 80, height: 20 } }
    contains(node: unknown) { return node === this }
  }
  const doc = {
    body: {}, activeElement: {} as object, hit: true, hidden: false,
    getElementById: (id: string) => actions().some(b => b.props.id === id) ? new Action(id) : null,
    querySelector: () => ({ getBoundingClientRect: () => ({ bottom: 77 }) }),
    elementFromPoint: () => doc.hit ? doc.activeElement : null,
  }
  const globals = {
    document: doc, HTMLButtonElement: Action, IntersectionObserver: Observer, CSSTransition: Transition,
    window: { matchMedia: (q: string) => q.includes('prefers-reduced-motion') ? reduced : media, IntersectionObserver: Observer },
  }
  const rows = ['A', 'B'].map(request_id => ({ request_id, result: 'success', started_at: 1 }))
  const opened: string[] = []
  const app = renderer.createApp({ render: () => h(Results, {
    rows, confirmedEmpty: false, showingSnapshot: false, loading: false,
    onShow: (row: typeof rows[number]) => opened.push(row.request_id),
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
  return { root, app, remove, actions, focus, opened, region, doc, hold, cross, observers, globals, finished, reduced }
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
