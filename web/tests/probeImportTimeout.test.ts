import { afterEach, expect, mock, test } from 'bun:test'
import { accountsApi } from '../src/api/accounts.ts'

const originalFetch = globalThis.fetch
const originalSetTimeout = globalThis.setTimeout

afterEach(() => {
  globalThis.fetch = originalFetch
  globalThis.setTimeout = originalSetTimeout
  mock.restore()
})

test('probeAndImport uses a timeout covering the 120s backend probe budget', async () => {
  const timeouts: number[] = []
  globalThis.setTimeout = ((fn: (...args: unknown[]) => void, ms?: number, ...args: unknown[]) => {
    timeouts.push(Number(ms))
    return originalSetTimeout(fn, ms, ...args)
  }) as typeof setTimeout
  globalThis.fetch = mock(async () => Response.json({ imported_count: 8, accounts: [] })) as typeof fetch

  const result = await accountsApi.probeAndImport({ cookies: 'SID=sid; SAPISID=sapi', proxy_url: 'turn:relay.invalid:3478' })
  expect(result.imported_count).toBe(8)
  expect(timeouts).toContain(130_000)
  expect(timeouts).not.toContain(30_000)
})
