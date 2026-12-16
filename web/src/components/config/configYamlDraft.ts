import YAML, { isAlias, isMap, isScalar, isSeq, type ParsedNode } from 'yaml'
import type { ParsedConfigYaml } from './types.ts'

function record(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && Object.getPrototypeOf(value) === Object.prototype
}

function owns(obj: object, key: string): boolean {
  return Object.prototype.hasOwnProperty.call(obj, key)
}

export function parseConfig(source: string): ParsedConfigYaml {
  const value: unknown = YAML.parse(source) ?? {}
  if (!record(value)) throw new Error('YAML 顶层必须是字典结构')
  return value
}

// This is a rendering constraint, not YAML validation. Keep the original
// source available (including unsupported rows) and never submit a subset.
export function unsupportedModelRules(defaults: unknown): string | undefined {
  if (defaults == null) return
  if (!record(defaults)) return 'model_defaults'
  const { profiles, models } = defaults
  const editable = (row: unknown) => record(row)
    && [row.default_tools, row.clear_generation_config_indexes, row.lock_generation_config_indexes]
      .every(field => field == null || Array.isArray(field))
  if (profiles != null) {
    if (!Array.isArray(profiles)) return 'model_defaults.profiles'
    const index = profiles.findIndex(row => !editable(row) || (row.match != null && !record(row.match)))
    if (index !== -1) return `model_defaults.profiles[${index}]`
  }
  if (models != null && (!record(models) || !Object.values(models).every(editable))) return 'model_defaults.models'
}

// Visual controls submit immutable changes. Unchanged subtrees (including aliases)
// share references, so neither equality nor the patch needs to expand them.
export function sameConfig(a: unknown, b: unknown): boolean {
  if (Object.is(a, b)) return true
  if (Array.isArray(a) && Array.isArray(b)) {
    return a.length === b.length && a.every((v, i) => sameConfig(v, b[i]))
  }
  if (!record(a) || !record(b)) return false
  const keys = Object.keys(a).filter(k => a[k] !== undefined)
  return keys.length === Object.keys(b).filter(k => b[k] !== undefined).length
    && keys.every(k => owns(b, k) && sameConfig(a[k], b[k]))
}

const sourceSchema = { schema: 'failsafe', uniqueKeys: false, resolveKnownTags: false }

function syntax(source: string) {
  // PyYAML reads the file on the server. Keep already-written scalars as syntax,
  // not JS numbers/booleans: e.g. 0012 and "off" must retain their meanings.
  const doc = YAML.parseDocument(source, sourceSchema)
  if (doc.errors.length) throw doc.errors[0]
  return doc
}

function fresh(value: unknown): ParsedNode {
  // Explicit quotes on new strings; simple field names stay readable. Reuse
  // the library's 1.1 compatibility check for ambiguous new mapping keys.
  const doc = syntax(YAML.stringify(value, {
    compat: 'yaml-1.1', defaultStringType: 'QUOTE_DOUBLE', defaultKeyType: 'PLAIN',
  }))
  if (!doc.contents) throw new Error('无法生成配置节点')
  return doc.contents
}

function sourceOnly(): never {
  throw new Error('此处的 YAML 结构无法安全地用表单修改，请在「YAML 源码」中编辑')
}

function patch(
  node: ParsedNode | null, typed: ParsedNode | null, prev: unknown, next: unknown,
): ParsedNode | null {
  if (sameConfig(prev, next)) return node
  if (isAlias(node) || node?.tag || node?.anchor) return sourceOnly()

  if (isMap(node) && isMap(typed) && record(prev) && record(next)) {
    const original = node.items.map((pair, i) => ({ pair, typedPair: typed.items[i] }))
    for (const key of new Set([...Object.keys(prev), ...Object.keys(next)])) {
      const was = owns(prev, key) && prev[key] !== undefined
      const now = owns(next, key) && next[key] !== undefined
      if (was === now && (!now || sameConfig(prev[key], next[key]))) continue
      // Only address an exact source key. JS object keys may have normalized
      // numeric YAML keys (e.g. 01 -> "1"); never overwrite a namesake.
      const candidates = original.filter(({ pair, typedPair }) => {
        if (!isScalar(pair.key) || !isScalar(typedPair.key)) return sourceOnly()
        return pair.key.value === key || String(typedPair.key.value ?? '') === key
      })
      const hit = candidates[0]
      if (candidates.length > 1 || was !== Boolean(hit)) return sourceOnly()
      if (hit) {
        const { pair, typedPair } = hit
        const k = pair.key
        if (!isScalar(k) || k.tag || k.value !== key || (k.type === 'PLAIN'
          && YAML.parse(key, { version: '1.1', logLevel: 'silent' }) !== key)) return sourceOnly()
        if (now) pair.value = patch(pair.value, typedPair.value, prev[key], next[key])
        else node.items.splice(node.items.indexOf(pair), 1)
      } else {
        const one = fresh({ [key]: next[key] })
        if (!isMap(one)) return sourceOnly()
        node.items.push(one.items[0])
      }
    }
    return node
  }

  if (isSeq(node) && isSeq(typed) && Array.isArray(prev) && Array.isArray(next)) {
    if (node.items.length !== prev.length) return sourceOnly()
    // A profile/tag deletion must remove its own node, not rewrite the next row.
    let start = 0, end = 0
    const limit = Math.min(prev.length, next.length)
    while (start < limit && Object.is(prev[start], next[start])) start++
    while (end < limit && Object.is(prev[prev.length - end - 1], next[next.length - end - 1])) end++
    // [010, 10] is [10, 10] to the form, but [8, 10] to PyYAML. If removal
    // could refer to either source item, never guess which spelling to keep.
    if (start + end > limit) return sourceOnly()
    const added = next.slice(start, next.length - end)
    const count = prev.length - start - end
    const items = added.map((item, i) => count === added.length
      ? patch(node.items[start + i], typed.items[start + i], prev[start + i], item) ?? fresh(item)
      : fresh(item))
    node.items.splice(start, count, ...items)
    return node
  }

  const replacement = fresh(next)
  if (node) {
    replacement.comment = node.comment
    replacement.commentBefore = node.commentBefore
    replacement.spaceBefore = node.spaceBefore
  }
  return replacement
}

// Keep parseDocument's single-document checks and annotated errors on failure.
function checkedDocuments(source: string) {
  const doc = syntax(source)
  const typed = YAML.parseDocument(source)
  if (typed.errors.length) throw typed.errors[0]
  return { doc, typed }
}

function editDocuments(source: string) {
  // Only tokenization is schema-independent. Feed each token to two
  // composers: we patch the source tree and check keys against the typed one.
  const raw = new YAML.Composer(sourceSchema)
  const resolved = new YAML.Composer()
  for (const token of new YAML.Parser().parse(source)) {
    // A document emitted before end() means another document has started.
    if (!raw.next(token).next().done || !resolved.next(token).next().done) return checkedDocuments(source)
  }
  const [doc] = raw.end(true, source.length)
  const [typed] = resolved.end(true, source.length)
  if (doc.errors.length || typed.errors.length) return checkedDocuments(source)
  return { doc, typed }
}

export function applyVisualEdit(source: string, previous: ParsedConfigYaml, next: ParsedConfigYaml): string {
  if (sameConfig(previous, next)) return source
  const { doc, typed } = editDocuments(source)
  doc.contents = patch(doc.contents, typed.contents, previous, next)
  return doc.toString({ lineWidth: 0 })
}
