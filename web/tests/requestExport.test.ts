import { expect, test } from 'bun:test'
import { operationsApi } from '../src/api/operations.ts'

test.each([
  [2, 2, null, false],
  [2, 2, 'true', true],
  [2, 5, null, true],
] as const)('history export retains the partial download status (%d/%d, header %s)', async (count, total, header, truncated) => {
  const originalFetch = globalThis.fetch
  globalThis.fetch = Object.assign(async (url: string | URL | Request) => {
    expect(String(url)).toBe('/api/requests/export?model=fixture&items_only=true')
    const headers = new Headers({
      'X-AIStudio-Export-Count': String(count),
      'X-AIStudio-Export-Total': String(total),
    })
    if (header !== null) headers.set('X-AIStudio-Export-Truncated', header)
    return new Response('[{},{}]', { headers })
  }, { preconnect: originalFetch.preconnect })
  try {
    const exported = await operationsApi.exportRequests(new URLSearchParams({ model: 'fixture' }))
    expect({ count: exported.count, total: exported.total, truncated: exported.truncated }).toEqual({ count, total, truncated })
    expect(await exported.blob.text()).toBe('[{},{}]')
  } finally {
    globalThis.fetch = originalFetch
  }
})
