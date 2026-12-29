import assert from 'node:assert/strict'
import { spawnSync } from 'node:child_process'
import { mkdtemp, mkdir, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import path from 'node:path'
import test from 'node:test'
import { fileURLToPath } from 'node:url'

test('asset checks only normalize the generated preload helper, not application text', async (t) => {
  const root = await mkdtemp(path.join(tmpdir(), 'static-check-'))
  t.after(() => rm(root, { recursive: true, force: true }))
  const a = path.join(root, 'a')
  const b = path.join(root, 'b')
  await Promise.all([mkdir(a), mkdir(b)])
  const script = fileURLToPath(new URL('./verify_static_assets.mjs', import.meta.url))
  const compare = () => spawnSync(process.execPath, [script, a, b], { encoding: 'utf8' }).status
  const built = 'reject(new Error(`Unable to preload CSS for ${url}`));'
  const committed = 'reject(Error(`Unable to preload CSS for ${url}`));'
  await writeFile(path.join(a, 'app.js'), built)
  await writeFile(path.join(b, 'app.js'), committed)
  assert.equal(compare(), 0)
  await writeFile(path.join(a, 'app.js'), built + 'show("new Error(");')
  await writeFile(path.join(b, 'app.js'), committed + 'show("Error(");')
  assert.equal(compare(), 1)
})
