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
  const [a, b] = ['a', 'b'].map(side => path.join(root, side))
  await Promise.all([a, b].map(d => mkdir(path.join(d, 'assets'), { recursive: true })))
  const script = fileURLToPath(new URL('./verify_static_assets.mjs', import.meta.url))
  const compare = () => spawnSync(process.execPath, [script, a, b], { encoding: 'utf8' }).status
  const left = path.join(a, 'assets/app-ABCDEFGH.js')
  const right = path.join(b, 'assets/app-IJKLMNOP.js')
  const writeChunks = (x, y) => Promise.all([writeFile(left, x), writeFile(right, y)])
  const built = 'reject(new Error(`Unable to preload CSS for ${url}`));'
  const committed = 'reject(Error(`Unable to preload CSS for ${url}`));'
  const imports = hash => `import('./app-${hash}.js'); const urls = ["assets/app-${hash}.js", "/assets/app-${hash}.js"]`
  await writeChunks(built + imports('ABCDEFGH'), committed + imports('IJKLMNOP'))
  assert.equal(compare(), 1, 'matching chunks alone cannot launch the console without index.html')
  await writeFile(path.join(a, 'index.html'), '<script src="/assets/app-ABCDEFGH.js?v=1#top"></script>')
  await writeFile(path.join(b, 'index.html'), '<script src="/assets/app-IJKLMNOP.js?v=1#top"></script>')
  assert.equal(compare(), 0)

  await t.test('unrelated application text must match', async () => {
    await writeChunks(built + 'show("new Error(");', committed + 'show("Error(");')
    assert.equal(compare(), 1)
  })
  await t.test('invalid UTF-8 is not normalized to a replacement character', async () => {
    await writeChunks(Buffer.from([0xff]), Buffer.from([0xfe]))
    assert.equal(compare(), 1)
    await writeChunks(built, committed)
  })
  await t.test('public names and literal helper text must match exactly', async () => {
    for (const [nameA, nameB, textA, textB] of [
      ['doc-abcdefgh.txt', 'doc-ijklmnop.txt', 'public', 'public'],
      ['help.js', 'help.js', 'export default ' + JSON.stringify(built), 'export default ' + JSON.stringify(committed)],
    ]) {
      const files = [path.join(a, nameA), path.join(b, nameB)]
      await Promise.all([writeFile(files[0], textA), writeFile(files[1], textB)])
      assert.equal(compare(), 1, nameA)
      await Promise.all(files.map(file => rm(file)))
    }
  })
  await t.test('only local generated asset references are normalized', async (t) => {
    const links = [a, b].map(root => path.join(root, 'docs', 'links.txt'))
    await Promise.all(links.map(file => mkdir(path.dirname(file))))
    t.after(() => Promise.all(links.map(file => rm(file))))
    for (const [value, expected] of [
      ['../assets/app-HASH.js', 0], ['assets/app-HASH.js', 1], ['/docs/app-HASH.js', 1],
      ['https://cdn.example/assets/app-HASH.js', 1], ['/assets/snapshot-app-HASH.js', 1], ['/assets/app-HASH.js.map', 1],
    ]) {
      await writeFile(links[0], value.replace('HASH', 'ABCDEFGH'))
      await writeFile(links[1], value.replace('HASH', 'IJKLMNOP'))
      assert.equal(compare(), expected, value)
    }
  })
  await t.test('extra symlink is rejected', async () => {
    await symlink('index.html', path.join(a, 'unexpected.html'))
    assert.equal(compare(), 1)
  })
})
