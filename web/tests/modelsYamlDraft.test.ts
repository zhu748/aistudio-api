import { describe, expect, test } from 'bun:test'
import { effectScope, nextTick, ref } from 'vue'
import YAML from 'yaml'
import { useConfigYamlDraft } from '../src/components/config/useConfigYamlDraft.ts'
import { applyVisualEdit, parseConfig } from '../src/components/config/configYamlDraft.ts'

const source = '# operator note\nmodel_defaults:\n  profiles: [{ name: existing }]\n  drop_unsupported_params: false\nother: { quoted: "off", code: 0012 }\n'
function setup(text?: string) {
  const prop = ref(text)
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
    prop.value = ''
    await nextTick()
    draft.updateForm({ model_defaults: { profiles: [{ name: 'first' }] } })
    const submitted = draft.prepareSave()!
    expect(parseConfig(submitted.text).model_defaults?.profiles?.[0].name).toBe('first')
    draft.saved(submitted)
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
    prop.value = 'next: 1\n'
    await nextTick()
    expect(draft.config.value.next).toBe(1)
    draft.selectTab('yaml')
    draft.rawYaml.value = 'local: 2\n'
    prop.value = ''
    await nextTick()
    expect(draft.rawYaml.value).toBe('local: 2\n')
    expect(draft.externalYaml.value).toBe('')
    expect(() => draft.prepareSave()).toThrow()
    draft.accept('')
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
    draft.saved(submitted)
    prop.value = submitted.text
    await nextTick()
    expect(draft.rawYaml.value).toBe('')
    expect(draft.prepareSave()!.text).toBe('')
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
    draft.saved(submitted)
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
})
