import { readdir, readFile } from 'node:fs/promises'
import path from 'node:path'

const [builtDir, committedDir] = process.argv.slice(2)

if (!builtDir || !committedDir) {
  console.error('Usage: bun verify_static_assets.mjs <build-dir> <committed-dir>')
  process.exit(2)
}

const hashedAssetPattern = /-([A-Za-z0-9_-]{8})(?=\.[^.]+$)/g
const decoder = new TextDecoder('utf-8', { fatal: true, ignoreBOM: true })
const textExtensions = new Set(['.css', '.html', '.js', '.json', '.map', '.svg', '.txt'])

// Vite's configured output pattern is assets/[name]-[hash].[ext].
// Literal public filenames and directory names must not be normalized.
function normalizeAssetPath(file) {
  return path.posix.dirname(file) === 'assets' ? file.replace(hashedAssetPattern, '-<hash>') : file
}

async function readTree(root) {
  const entries = []

  async function visit(directory) {
    for (const child of await readdir(directory, { withFileTypes: true })) {
      const absolutePath = path.join(directory, child.name)
      if (child.isDirectory()) {
        await visit(absolutePath)
      } else if (child.isFile()) {
        entries.push(path.relative(root, absolutePath).split(path.sep).join('/'))
      } else {
        throw new Error(`Unexpected non-regular asset: ${absolutePath}`)
      }
    }
  }

  await visit(root)
  return entries
}

async function normalizedTree(root) {
  const entries = await readTree(root)
  const replacements = entries
    .filter(file => file !== normalizeAssetPath(file))
    .map(file => [path.posix.basename(file), path.posix.basename(normalizeAssetPath(file))])

  const files = new Map()
  for (const entry of entries) {
    const normalizedPath = normalizeAssetPath(entry)
    if (files.has(normalizedPath)) {
      throw new Error(`Multiple assets normalize to ${normalizedPath} in ${root}`)
    }

    let bytes = await readFile(path.join(root, entry))
    const ext = path.extname(entry).toLowerCase()
    if (textExtensions.has(ext)) {
      // Only normalize paths to this build's assets, never a matching CDN or public filename.
      const relative = path.posix.relative(path.posix.dirname(entry), 'assets')
      const dir = relative ? relative + '/' : ''
      const prefixes = ['/assets/', dir, './' + dir]
      if (ext === '.js' && entry !== normalizedPath) prefixes.push('assets/') // Vite preload dependency list
      let content = decoder.decode(bytes)
      for (const [name, normalized] of replacements) {
        content = content.replaceAll(name, (match, i) => {
          if (/[^\s"'`)?#]/.test(content.charAt(i + name.length))) return match
          const local = prefixes.some(prefix => content.endsWith(prefix, i) &&
            !/[^\s"'`(=]/.test(content.charAt(i - prefix.length - 1)))
          return local ? normalized : match
        })
      }
      if (ext === '.js') {
        // Bun's minifier may emit either equivalent form for Vite's preload helper.
        content = content.replaceAll('new Error(`Unable to preload CSS for ${', 'Error(`Unable to preload CSS for ${')
      }
      bytes = Buffer.from(content)
    }
    files.set(normalizedPath, bytes)
  }
  return files
}

const [built, committed] = await Promise.all([
  normalizedTree(path.resolve(builtDir)),
  normalizedTree(path.resolve(committedDir)),
])

const names = [...new Set([...built.keys(), ...committed.keys()])].sort()
const differences = names.filter((name) => {
  const builtBytes = built.get(name)
  const committedBytes = committed.get(name)
  return !builtBytes || !committedBytes || !builtBytes.equals(committedBytes)
})

if (differences.length) {
  console.error('Committed static assets differ from the build after normalizing 8-character asset hashes:')
  for (const name of differences.slice(0, 20)) {
    const status = !built.has(name) ? 'missing from build' : !committed.has(name) ? 'missing from committed assets' : 'content differs'
    console.error(`  ${name}: ${status}`)
    const builtBytes = built.get(name)
    const committedBytes = committed.get(name)
    if (builtBytes && committedBytes && textExtensions.has(path.extname(name).toLowerCase())) {
      const builtText = builtBytes.toString('utf8')
      const committedText = committedBytes.toString('utf8')
      let offset = 0
      while (offset < Math.min(builtText.length, committedText.length) && builtText[offset] === committedText[offset]) {
        offset += 1
      }
      const start = Math.max(0, offset - 80)
      const end = offset + 160
      console.error(`    build:     ${JSON.stringify(builtText.slice(start, end))}`)
      console.error(`    committed: ${JSON.stringify(committedText.slice(start, end))}`)
    }
  }
  if (differences.length > 20) {
    console.error(`  ... and ${differences.length - 20} more differences`)
  }
  process.exit(1)
}

console.log(`Verified ${built.size} static assets (ignoring generated hash suffixes).`)
