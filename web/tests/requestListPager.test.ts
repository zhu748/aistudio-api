import { expect, test } from 'bun:test'
import { ref } from 'vue'
import { requestListPageSize, useRequestListPager } from '../src/views/useRequestListPager.ts'

function fixture(read: (feedback?: AbortSignal) => Promise<boolean> = async () => true) {
  const submitted = ref({ scope: 'alpha', page: 1 })
  const commands: [string, number][] = []
  const pager = useRequestListPager<string>(
    () => submitted.value,
    (page) => {
      commands.push(['replace', page])
      submitted.value = { ...submitted.value, page }
    },
    (feedback) => {
      commands.push(['reload', submitted.value.page])
      return read(feedback)
    },
  )
  function result(page: number, total: number, scope = submitted.value.scope, feedback?: AbortSignal) {
    return pager.accept({
      page, total, page_size: requestListPageSize,
      items: total > (page - 1) * requestListPageSize ? [`${scope}-${page}`] : [],
    }, scope, feedback)
  }
  return { submitted, commands, pager, result }
}

test.each([[1, 1, 2], [2, 1, 3], [3, -1, 2], [2, -1, 1]] as const)(
  'failed turn from %i by %i keeps the displayed result and explicitly retries submitted page %i',
  (from, delta, to) => {
    const { submitted, commands, pager, result } = fixture()
    submitted.value.page = from
    expect(result(from, 125)).toBe(true)
    const previous = pager.displayed.value
    pager.turn(delta)
    expect(submitted.value.page).toBe(to)
    // The failed HTTP read does not accept a replacement. A second click must actually reload.
    expect(pager.displayed.value).toBe(previous)
    expect(pager.target(delta)).toBe(to)
    pager.turn(delta)
    expect(commands).toEqual([['replace', to], ['reload', to]])
    expect(result(to, 125)).toBe(true)
    expect(pager.displayed.value?.items).toEqual([`alpha-${to}`])
    expect(pager.pages.value).toBe(3)
  },
)
test('a different filter cannot turn from stale rows, even if its URL has the same page', () => {
  const { submitted, commands, pager, result } = fixture()
  submitted.value.page = 3
  result(3, 125)
  const previous = pager.displayed.value
  submitted.value = { scope: 'beta', page: 3 }
  expect(pager.sameFilters.value).toBe(false)
  expect(pager.target(-1)).toBeNull()
  pager.turn(-1)
  expect(result(3, 125, 'alpha')).toBe(false)
  expect(result(2, 125, 'beta')).toBe(false)
  expect(commands).toEqual([])
  expect(pager.displayed.value).toBe(previous)
  result(3, 101)
  expect(pager.sameFilters.value).toBe(true)
  pager.turn(-1)
  expect(commands).toEqual([['replace', 2]])
})
test('out-of-range data redirects to the last page instead of publishing a made-up result', async () => {
  const { submitted, commands, pager, result } = fixture()
  submitted.value.page = 3
  result(3, 125)
  const previous = pager.displayed.value
  const correction = result(3, 64)
  await pager.loadRoute()
  expect(await correction).toBe(true)
  expect(submitted.value.page).toBe(2)
  expect(pager.displayed.value).toBe(previous)
  pager.turn(-1)
  expect(commands).toEqual([['replace', 2], ['reload', 2], ['reload', 2]])
  result(2, 64)
  expect(pager.pages.value).toBe(2)
  expect(pager.target(1)).toBeNull()
  pager.turn(1)
  expect(commands).toHaveLength(3)
})
test('first read failure has no displayed page; an empty deep link is reread at page 1', async () => {
  const { submitted, commands, pager, result } = fixture()
  submitted.value.page = 4
  expect(pager.displayed.value).toBeNull()
  pager.turn(-1)
  pager.turn(1)
  expect(commands).toEqual([])
  const correction = result(4, 0)
  await pager.loadRoute()
  expect(await correction).toBe(true)
  expect(pager.displayed.value).toBeNull()
  expect(commands).toEqual([['replace', 1], ['reload', 1]])
  result(1, 0)
  expect(pager.displayed.value).toMatchObject({ page: 1, total: 0, items: [] })
  expect(pager.pages.value).toBe(1)
  expect([pager.target(-1), pager.target(1)]).toEqual([null, null])
})

test.each([true, false])('correction waits for the watcher and forwards its actual result (%p)', async (ok) => {
  let finish!: (ok: boolean) => void
  const { submitted, commands, pager, result } = fixture(() => new Promise(resolve => { finish = resolve }))
  submitted.value.page = 3
  result(3, 125)
  let settled = false
  const correction = Promise.resolve(result(3, 64)).then(ok => { settled = true; return ok })
  const read = pager.loadRoute()
  await new Promise(resolve => setTimeout(resolve, 0))
  expect(settled).toBe(false)
  expect(commands).toEqual([['replace', 2], ['reload', 2]])
  finish(ok)
  expect(await read).toBe(ok)
  expect(await correction).toBe(ok)
})
test('a different filter or a navigation with no matching watcher cannot complete a correction', async () => {
  const { submitted, commands, pager, result } = fixture()
  submitted.value.page = 3
  const correction = result(3, 64)
  submitted.value = { scope: 'beta', page: 2 }
  await pager.loadRoute()
  expect(await correction).toBe(false)
  expect(commands).toEqual([['replace', 2], ['reload', 2]])
  expect(await result(2, 0)).toBe(false)
  expect(commands).toEqual([['replace', 2], ['reload', 2], ['replace', 1]])
})

test.each([true, false])('only a live corrective read inherits the original feedback owner (abandoned: %p)', async (abandon) => {
  const seen: (AbortSignal | undefined)[] = []
  const { submitted, pager, result } = fixture(async signal => { seen.push(signal); return true })
  submitted.value.page = 3
  const owner = new AbortController()
  const correction = result(3, 64, 'alpha', owner.signal)
  if (abandon) owner.abort()
  await pager.loadRoute()
  expect(seen).toEqual([abandon ? undefined : owner.signal])
  expect(await correction).toBe(!abandon)
})
