import { afterEach, expect, test } from 'bun:test'
import { updatesApi, type Deployment, type VersionCheck } from '../src/api/updates.ts'

const originalFetch = globalThis.fetch
const sha = 'b'.repeat(40)
const receipt: Deployment = { target: sha, id: 'dep-updated1234', previous: 'dep-original123', state: 'submitted' }
const check: VersionCheck = { head: sha, checked_at: '2026-12-12', release: '', assets: 0, reason: '', confirmation: 'fresh' }

afterEach(() => { globalThis.fetch = originalFetch })

function installMock(answer: (path: string, init: RequestInit) => Response) {
  const paths: string[] = []
  globalThis.fetch = (async (path: string, init: RequestInit) => {
    paths.push(path)
    expect(init.redirect).toBe('error')
    expect(init.cache).toBe('no-store')
    return answer(path, init)
  }) as typeof fetch
  return paths
}

test('write-only token stays out of URLs and deployment body', async () => {
  const token = 'github_fake_only_for_test'
  const paths = installMock((path, init) => {
    expect(path).not.toContain(token)
    const data = JSON.parse(String(init.body || '{}'))
    if (path === '/api/updates/token') expect(data).toEqual({ token, revision: 'one' })
    else expect(JSON.stringify(data)).not.toContain(token)
    if (path === '/api/updates/apply') {
      expect(data).toEqual({ confirmation: 'fresh', target: sha, accept_ephemeral: true })
      return Response.json(receipt, { status: 202 })
    }
    return Response.json({ token_set: true })
  })
  await updatesApi.local()
  await updatesApi.token(token, 'one')
  await updatesApi.check()
  await expect(updatesApi.apply({ ...check, confirmation: undefined })).rejects.toThrow()
  await expect(updatesApi.apply({ ...check, head: 'other' })).rejects.toThrow()
  expect(await updatesApi.apply(check)).toEqual(receipt)
  expect(paths).toEqual(['/api/updates', '/api/updates/token', '/api/updates/check', '/api/updates/apply'])
})

test('switch verification requires the installed SHA, live deployment ID, liveness and readiness', async () => {
  const live = { current: sha, live: sha, live_id: receipt.id, busy: false }
  for (const changed of [{ live: 'a'.repeat(40) }, { current: '' }, { busy: true }, { live_id: receipt.previous }, { live_id: 'dep-other12345' }]) {
    const paths = installMock(() => Response.json({ ...live, ...changed }))
    expect(await updatesApi.verify(receipt)).toBe('pending')
    expect(paths).toEqual(['/api/updates/status'])
  }
  installMock(() => Response.json({ ...live, deployment: { ...receipt, state: 'failed' } }))
  expect(await updatesApi.verify(receipt)).toBe('failed')
  for (const ok of [true, false]) for (const ready of [true, false]) {
    const paths = installMock(path => {
      if (path === '/healthz') return Response.json({ status: ok ? 'ok' : 'failed' })
      if (path === '/api/ready') return Response.json({ ready }, { status: ready ? 200 : 503 })
      return Response.json(live)
    })
    expect(await updatesApi.verify(receipt)).toBe(ok && ready ? 'healthy' : 'degraded')
    expect(paths).toEqual(['/api/updates/status', '/healthz', '/api/ready'])
  }
})

test('native restart uses the confirmed signed SHA, never accepts a success claim or a different commit', async () => {
  const candidate = { tag: 'v2', commit: sha, confirmation: 'one-use' }
  const paths = installMock((path, init) => {
    expect(path).toBe('/api/updates/native-apply')
    expect(JSON.parse(String(init.body))).toEqual({ target: sha, confirmation: 'one-use', accept_restart: true })
    return Response.json({ target: sha, state: 'restarting' }, { status: 202 })
  })
  await expect(updatesApi.applyNative({ ...candidate, confirmation: '' })).rejects.toThrow()
  await updatesApi.applyNative(candidate)
  expect(paths).toHaveLength(1)
  for (const [target, state, status] of [[sha, 'healthy', 202], ['a'.repeat(40), 'restarting', 202], [sha, 'restarting', 200]] as const) {
    installMock(() => Response.json({ target, state }, { status }))
    await expect(updatesApi.applyNative(candidate)).rejects.toThrow()
  }
})
