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
      'Content-Type': 'application/json; charset=UTF-8',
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

test('log pages request only items without mutating the caller’s filters', async () => {
  const filters = new URLSearchParams({ page: '2', search: 'a&b' })
  const originalFetch = globalThis.fetch
  globalThis.fetch = Object.assign(async (url: string | URL | Request) => {
    expect(String(url)).toBe('/api/logs/history?page=2&search=a%26b&items_only=true')
    return Response.json({ page: 2, items: [{ message: 'fixture' }] })
  }, { preconnect: originalFetch.preconnect })
  try {
    expect((await operationsApi.logs(filters)).items[0]?.message).toBe('fixture')
    expect(filters.toString()).toBe('page=2&search=a%26b')
  } finally {
    globalThis.fetch = originalFetch
  }
})

test.each([
  [204, '0', '0', null, 'application/json'],
  [206, '1', '1', '[{}]', 'application/json'],
  [200, null, '0', '[]', 'application/json'],
  [200, '0', null, '[]', 'application/json'],
  [200, '0', '', '[]', 'application/json'],
  [200, '-1', '1', '[]', 'application/json'],
  [200, '0', '1e2', '[]', 'application/json'],
  [200, '0', '9007199254740992', '[]', 'application/json'],
  [200, '2', '1', '[{},{}]', 'application/json'],
  [200, '0', '0', '', 'application/json'],
  [200, '0', '0', '<html></html>', 'text/html'],
] as const)('export rejects an unexpected response (%d %p/%p %p %s)', async (status, count, total, body, type) => {
  const original = globalThis.fetch
  globalThis.fetch = Object.assign(async () => {
    const headers = new Headers({ 'Content-Type': type })
    if (count !== null) headers.set('X-AIStudio-Export-Count', count)
    if (total !== null) headers.set('X-AIStudio-Export-Total', total)
    return new Response(body, { headers, status })
  }, { preconnect: original.preconnect })
  try {
    await expect(operationsApi.exportRequests(new URLSearchParams())).rejects.toThrow()
  } finally {
    globalThis.fetch = original
  }
})

test('a caller can abort the in-flight history download, including a fetch that resolves anyway', async () => {
  const original = globalThis.fetch
  const owner = new AbortController()
  let aborted = false
  globalThis.fetch = Object.assign(async (_: unknown, options?: RequestInit) => {
    options?.signal?.addEventListener('abort', () => { aborted = true })
    owner.abort()
    return new Response('[]', { headers: {
      'Content-Type': 'application/json', 'X-AIStudio-Export-Count': '0', 'X-AIStudio-Export-Total': '0',
    } })
  }, { preconnect: original.preconnect })
  try {
    await expect(operationsApi.exportRequests(new URLSearchParams(), owner.signal)).rejects.toThrow()
    expect(aborted).toBe(true)
  } finally {
    globalThis.fetch = original
  }
})

test.each([
  [204, null, 'application/json', 'req_A.client.json'],
  [206, '{}', 'application/json', 'req_A.client.json'],
  [200, '', 'application/json', 'req_A.client.json'],
  [200, '<html/>', 'text/html', 'req_A.client.json'],
  [200, '{"available":false}', 'application/json', ''],
  [200, '{}', 'application/json', 'req_B.client.json'],
  [200, '{}', 'application/json', 'req_A.upstream.ok.json'],
] as const)('reject a non-file or mismatched client download (%d %p %s %s)', async (status, body, type, name) => {
  const original = globalThis.fetch
  globalThis.fetch = Object.assign(async () => {
    const headers = new Headers({ 'Content-Type': type })
    if (name) headers.set('Content-Disposition', `attachment; filename="${name}"`)
    return new Response(body, { status, headers })
  }, { preconnect: original.preconnect })
  try {
    await expect(operationsApi.clientCaptureBlob('req_A')).rejects.toThrow()
  } finally {
    globalThis.fetch = original
  }
})
