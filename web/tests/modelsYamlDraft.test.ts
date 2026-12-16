import { describe, expect, test } from 'bun:test'
import { effectScope, nextTick, ref } from 'vue'
import YAML from 'yaml'
import { useConfigYamlDraft } from '../src/components/config/useConfigYamlDraft.ts'
import { applyVisualEdit, parseConfig } from '../src/components/config/configYamlDraft.ts'

const source = '# operator note\nmodel_defaults:\n  profiles: [{ name: existing }]\n  drop_unsupported_params: false\nother: { quoted: "off", code: 0012 }\n'
const snapshot = (yaml_content: string, yaml_revision: string | null = yaml_content + '-rev') => ({ yaml_content, yaml_revision })
function setup(text?: string) {
  const prop = ref(text === undefined ? undefined : snapshot(text))
  const scope = effectScope()
  const draft = scope.run(() => useConfigYamlDraft(() => prop.value, () => {}))!
  return { draft, prop, scope }
}

describe('Models & Protocols YAML draft', () => {
  test('first load renders saved rules; neither mode submits an unchanged file', () => {
    const { draft, scope } = setup(source)
    expect(draft.config.value.model_defaults?.profiles?.[0].name).toBe('existing')
    for (const tab of ['visual', 'yaml', 'visual', 'yaml'] as const) {
      draft.selectTab(tab)
      expect(draft.rawYaml.value).toBe(source)
      expect(draft.prepareSave()).toBeUndefined()
    }
    scope.stop()
  })

  test('an empty loaded file can be edited; an undefined source cannot be saved', async () => {
    const { draft, prop, scope } = setup()
    expect(draft.prepareSave()).toBeUndefined()
    prop.value = snapshot('')
    await nextTick()
    draft.updateForm({ model_defaults: { profiles: [{ name: 'first' }] } })
    const submitted = draft.prepareSave()!
    expect(parseConfig(submitted.text).model_defaults?.profiles?.[0].name).toBe('first')
    draft.saved(submitted, snapshot(submitted.text).yaml_revision!)
    expect(draft.prepareSave()).toBeUndefined()
    scope.stop()
  })

  test('reverting a visual change restores original bytes and does not submit', () => {
    const { draft, scope } = setup(source)
    const orig = draft.config.value
    draft.updateForm({ ...orig, model_defaults: { ...orig.model_defaults, drop_unsupported_params: true } })
    expect(draft.dirty.value).toBe(true)
    draft.updateForm({ ...orig, model_defaults: { ...orig.model_defaults } })
    expect(draft.rawYaml.value).toBe(source)
    expect(draft.prepareSave()).toBeUndefined()
    scope.stop()
  })

  for (const broken of ['bad: [open\n', '- not-a-map\n', 'false\n']) {
    test('malformed/nonmapping input stays editable as exact source: ' + broken.trim(), () => {
      const { draft, scope } = setup(broken)
      expect(draft.activeTab.value).toBe('yaml')
      expect(draft.rawYaml.value).toBe(broken)
      expect(draft.prepareSave()).toBeUndefined()
      expect(() => draft.selectTab('visual')).toThrow()
      draft.rawYaml.value = 'good: [repaired]\n'
      expect(draft.prepareSave()!.text).toBe(draft.rawYaml.value)
      scope.stop()
    })
  }

  test('clean refresh adopts incoming text; changed incoming empty text cannot erase a local edit', async () => {
    const { draft, prop, scope } = setup(source)
    prop.value = snapshot('next: 1\n')
    await nextTick()
    expect(draft.config.value.next).toBe(1)
    draft.selectTab('yaml')
    draft.rawYaml.value = 'local: 2\n'
    prop.value = snapshot('')
    await nextTick()
    expect(draft.rawYaml.value).toBe('local: 2\n')
    expect(draft.external.value?.yaml_content).toBe('')
    expect(() => draft.prepareSave()).toThrow()
    draft.accept(snapshot(''))
    expect(draft.prepareSave()).toBeUndefined()
    scope.stop()
  })

  test('save, acknowledge, refresh: a newer raw draft survives and failures remain retryable', async () => {
    const { draft, prop, scope } = setup(source)
    draft.selectTab('yaml')
    draft.rawYaml.value = 'submitted: true\n'
    const submitted = draft.prepareSave()!
    expect(draft.prepareSave()!.text).toBe(submitted.text) // no success acknowledgment
    draft.rawYaml.value = ''
    draft.saved(submitted, snapshot(submitted.text).yaml_revision!)
    prop.value = snapshot(submitted.text)
    await nextTick()
    expect(draft.rawYaml.value).toBe('')
    expect(draft.prepareSave()!.text).toBe('')
    scope.stop()
  })

  test('two saves before refresh use the revision of each accepted submission', () => {
    const { draft, scope } = setup(source)
    draft.selectTab('yaml')
    draft.rawYaml.value = 'first: true\n'
    const first = draft.prepareSave()!
    expect(first.baseRevision).toBe(snapshot(source).yaml_revision!)
    draft.rawYaml.value = 'second: true\n'
    draft.saved(first, 'first-ack')
    expect(draft.prepareSave()!.baseRevision).toBe('first-ack')
    expect(draft.prepareSave()!.text).toBe('second: true\n')
    scope.stop()
  })

  test('a server conflict blocks repeat writes; an unrelated refresh cannot rebase a dirty draft', async () => {
    const { draft, prop, scope } = setup(source)
    draft.selectTab('yaml')
    draft.rawYaml.value = 'my: draft\n'
    draft.rejectedStaleSave()
    expect(() => draft.prepareSave()).toThrow()
    prop.value = snapshot(source) // a parent GET already in flight before the 409
    await nextTick()
    expect(draft.external.value).toBeNull()
    prop.value = snapshot('my: draft\n', 'delayed-match')
    await nextTick()
    expect(draft.external.value).toBeNull()
    draft.receive(snapshot(source, 'same-display-new-generation'), true)
    expect(() => draft.prepareSave()).toThrow()
    expect(draft.rawYaml.value).toBe('my: draft\n')
    draft.accept(draft.external.value!)
    draft.rawYaml.value = 'my: merged\n'
    expect(draft.prepareSave()!.baseRevision).toBe('same-display-new-generation')
    scope.stop()
  })

  test('a late 409 invalidates a previously fetched conflict candidate', async () => {
    const { draft, prop, scope } = setup('interval: 91\n')
    draft.selectTab('yaml')
    draft.rawYaml.value += 'model: edited\n'
    const submitted = draft.prepareSave()!
    prop.value = snapshot('interval: 277\n', 'first-read')
    await nextTick()
    expect(draft.external.value?.yaml_revision).toBe('first-read')
    draft.rejectedStaleSave()
    expect(draft.external.value).toBeNull()
    expect(draft.rawYaml.value).toBe(submitted.text)
    expect(() => draft.prepareSave()).toThrow()
    draft.receive(snapshot('interval: 411\n', 'recovery-read'), true)
    draft.accept(draft.external.value!)
    draft.rawYaml.value += 'model: merged\n'
    expect(draft.prepareSave()!.baseRevision).toBe('recovery-read')
    scope.stop()
  })

  test('an unreadable refresh is not an authoritative empty replacement', async () => {
    const { draft, prop, scope } = setup(source)
    prop.value = snapshot('', null)
    await nextTick()
    expect(draft.rawYaml.value).toBe(source)
    draft.selectTab('yaml')
    draft.rawYaml.value = 'local: true\n'
    prop.value = snapshot('', null)
    await nextTick()
    expect(draft.external.value).toBeUndefined()
    expect(draft.prepareSave()!.baseRevision).toBe(snapshot(source).yaml_revision!)
    scope.stop()
  })

  test('no unconditional write when the source has no usable revision', () => {
    const { draft, scope } = setup()
    draft.receive(snapshot('', null))
    expect(draft.prepareSave()).toBeUndefined()
    draft.updateForm({ model_defaults: { profiles: [{ name: 'first' }] } })
    expect(() => draft.prepareSave()).toThrow()
    scope.stop()
  })

  test('late raw-save acknowledgment cannot roll back a later comment-only visual origin', () => {
    const { draft, scope } = setup('')
    draft.selectTab('yaml')
    draft.rawYaml.value = source
    const submitted = draft.prepareSave()!
    const newer = '# drafted during save\n' + source
    draft.rawYaml.value = newer
    draft.selectTab('visual')
    const orig = draft.config.value
    draft.saved(submitted, snapshot(submitted.text).yaml_revision!)
    draft.updateForm({ ...orig, model_defaults: { ...orig.model_defaults, drop_unsupported_params: true } })
    draft.updateForm(orig)
    expect(draft.rawYaml.value).toBe(newer)
    expect(draft.prepareSave()!.text).toBe(newer)
    scope.stop()
  })
})

describe('visual edits change only the addressed YAML nodes', () => {
  test('styles, types, comments and aliases survive a real adjacent edit', () => {
    const text = source + 'weird: &x [yes, "YES", 01, 2026-03-04, "2026-03-04", 9007199254740993, ~, ""]\ncopy: *x\n'
    const before = parseConfig(text)
    const after = { ...before, model_defaults: { ...before.model_defaults, drop_unsupported_params: true } }
    const result = applyVisualEdit(text, before, after)
    expect(result).toContain('# operator note')
    expect(result).toContain('9007199254740993')
    expect(result).toContain('0012')
    const old = YAML.parse(text, { version: '1.1', intAsBigInt: true })
    const changed = YAML.parse(result, { version: '1.1', intAsBigInt: true })
    old.model_defaults.drop_unsupported_params = true
    expect(changed).toEqual(old)
    expect(changed.copy).toBe(changed.weird)
  })

  test('profile selectors stay separate from shared model fields on visual edits', () => {
    const text = 'model_defaults:\n  profiles: [{name: 0, match: {exact: [demo]}}]\n  models: {demo: {}}\n'
    const previous = parseConfig(text)
    const profile = previous.model_defaults!.profiles![0]
    const next = { model_defaults: {
      profiles: [{ ...profile, generation_config_defaults: { temperature: null } }],
      models: { demo: { generation_config_defaults: { temperature: 0 } } },
    } }
    expect(parseConfig(applyVisualEdit(text, previous, next))).toEqual(next)
  })

  test('remove the intended profile and preserve remaining source comments', () => {
    const text = 'model_defaults:\n  profiles:\n    - name: first # retired\n    - name: second # keeper\n'
    const previous = parseConfig(text)
    const profiles = previous.model_defaults!.profiles!.slice(1)
    const result = applyVisualEdit(text, previous, { model_defaults: { profiles } })
    expect(result).not.toContain('retired')
    expect(result).toContain('second # keeper')
  })

  test('refuse edits to ambiguous keys, permit a distinct new string key', () => {
    const { draft, scope } = setup('model_defaults:\n  models: {01: {}, "1": {}}\n')
    const previous = draft.config.value.model_defaults!.models
    const withModel = (key: string) => ({ model_defaults: { models: { ...previous, [key]: { is_image_model: true } } } })
    for (const key of ['01', '1']) {
      expect(() => draft.updateForm(withModel(key))).toThrow()
      expect(draft.prepareSave()).toBeUndefined()
    }
    draft.updateForm(withModel('02'))
    expect(draft.prepareSave()!.text).toContain('"02"')
    scope.stop()
  })

  test('ambiguous sequence deletion never picks between distinct PyYAML scalars', () => {
    const text = 'model_defaults: {models: {m: {clear_generation_config_indexes: [010, 10]}}}\n'
    const { draft, scope } = setup(text)
    expect(() => draft.updateForm({ model_defaults: { models: { m: { clear_generation_config_indexes: [10] } } } })).toThrow()
    expect(draft.rawYaml.value).toBe(text)
    expect(draft.prepareSave()).toBeUndefined()
    scope.stop()
  })

  test('edits through an alias are refused, the source tab is still usable', () => {
    const text = 'original: &o { drop_unsupported_params: false }\nmodel_defaults: *o\n'
    const { draft, scope } = setup(text)
    expect(() => draft.updateForm({ ...draft.config.value, model_defaults: { drop_unsupported_params: true } })).toThrow()
    draft.selectTab('yaml')
    expect(draft.rawYaml.value).toBe(text)
    expect(draft.prepareSave()).toBeUndefined()
    scope.stop()
  })

  test('one pass over the current source per edit, including mixed endings and comments', () => {
    const original = '# comment\r\n---\n' + source + 'note: |\r\n  one\n  two\n...\r\n'
    const { draft, scope } = setup(original)
    const parse = YAML.Parser.prototype.parse
    const scanned: string[] = []
    // Count only complete document scans, not new scalars or key checks.
    YAML.Parser.prototype.parse = function* (text, incomplete) {
      if (text.includes('# operator note')) scanned.push(text)
      yield* parse.call(this, text, incomplete)
    }
    try {
      const base = draft.config.value
      const edit = (name: string) => draft.updateForm({
        ...base, model_defaults: { ...base.model_defaults, profiles: [{ name }] },
      })
      edit('one')
      const first = draft.rawYaml.value
      edit('two')
      const second = draft.prepareSave()!
      expect(second.text).toContain('name: "two"')
      expect(second.text).toContain('0012')
      expect(second.text).toContain('# comment')
      expect(second.baseRevision).toBe(snapshot(original).yaml_revision!)
      draft.updateForm(base)
      expect(draft.rawYaml.value).toBe(original)
      expect(draft.prepareSave()).toBeUndefined()
      expect(scanned).toEqual([original, first])
    } finally {
      YAML.Parser.prototype.parse = parse
      scope.stop()
    }
  })

  test('both schemas can consume frozen tokens for aliases, flow and block values', () => {
    const text = '%YAML 1.2\n---\n' + source +
      'extra: &opts { number: 0012, enabled: true }\notherOptions: *opts\nsummary: >-\n  sample\n...\n'
    const previous = parseConfig(text)
    const parse = YAML.Parser.prototype.parse
    function freeze(value: unknown) {
      if (value && typeof value === 'object') {
        for (const child of Object.values(value)) freeze(child)
        Object.freeze(value)
      }
    }
    YAML.Parser.prototype.parse = function* (src, incomplete) {
      for (const token of parse.call(this, src, incomplete)) {
        if (src === text) freeze(token)
        yield token
      }
    }
    try {
      const changed = applyVisualEdit(text, previous, { ...previous, extraFlag: true })
      const parsed = parseConfig(changed)
      expect(parsed).toEqual({ ...previous, extraFlag: true })
      expect(parsed.extra).toBe(parsed.otherOptions)
      expect(changed).toContain('number: 0012')
    } finally { YAML.Parser.prototype.parse = parse }
  })

  for (const text of ['one: 1\none: 2\n', 'one: 1\n---\ntwo: 2\n', 'one: [open\n']) {
    test('preserve annotated parse errors instead of patching the first usable mapping: ' + text.trim(), () => {
      const error = YAML.parseDocument(text).errors[0]
      expect(error).toBeDefined()
      expect(() => applyVisualEdit(text, {}, { extra: true })).toThrow(error.message)
    })
  }
})
