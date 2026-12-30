import assert from 'node:assert/strict'
import { spawnSync } from 'node:child_process'
import { mkdtemp, mkdir, rm, symlink, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import path from 'node:path'
import test from 'node:test'
import { fileURLToPath } from 'node:url'

test('asset verifier accepts only generated differences', async (t) => {
  const root = await mkdtemp(path.join(tmpdir(), 'static-check-'))
  t.after(() => rm(root, { recursive: true, force: true }))
  const a = path.join(root, 'a')
  const b = path.join(root, 'b')
  await Promise.all([a, b].map(d => mkdir(path.join(d, 'assets'), { recursive: true })))
  const script = fileURLToPath(new URL('./verify_static_assets.mjs', import.meta.url))
  const compare = () => spawnSync(process.execPath, [script, a, b], { encoding: 'utf8' }).status
  const left = path.join(a, 'assets/app-ABCDEFGH.js')
  const right = path.join(b, 'assets/app-IJKLMNOP.js')
  const built = 'reject(new Error(`Unable to preload CSS for ${url}`));'
  const committed = 'reject(Error(`Unable to preload CSS for ${url}`));'
  await writeFile(left, built)
  await writeFile(right, committed)
  await writeFile(path.join(a, 'index.html'), 'assets/app-ABCDEFGH.js')
  await writeFile(path.join(b, 'index.html'), 'assets/app-IJKLMNOP.js')
  assert.equal(compare(), 0)

  await t.test('unrelated application text must match', async () => {
    await writeFile(left, built + 'show("new Error(");')
    await writeFile(right, committed + 'show("Error(");')
    assert.equal(compare(), 1)
  })
  await t.test('invalid UTF-8 is not normalized to a replacement character', async () => {
    await writeFile(left, Buffer.from([0xff]))
    await writeFile(right, Buffer.from([0xfe]))
    assert.equal(compare(), 1)
    await writeFile(left, built)
    await writeFile(right, committed)
  })
  await t.test('public filenames must match exactly', async () => {
    const publicA = path.join(a, 'doc-abcdefgh.txt')
    const publicB = path.join(b, 'doc-ijklmnop.txt')
    await writeFile(publicA, 'public')
    await writeFile(publicB, 'public')
    assert.equal(compare(), 1)
    await Promise.all([rm(publicA), rm(publicB)])
  })
  await t.test('extra symlink is rejected', async () => {
    await symlink('index.html', path.join(a, 'unexpected.html'))
    assert.equal(compare(), 1)
  })
})
