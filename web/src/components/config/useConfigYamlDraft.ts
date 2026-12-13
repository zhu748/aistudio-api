import { computed, ref, shallowRef, watch } from 'vue'
import { applyVisualEdit, parseConfig, sameConfig } from './configYamlDraft.ts'
import type { ParsedConfigYaml } from './types.ts'
import type { ConfigYamlSource } from '../../types/system.ts'
import { errorMessage } from '../../utils/errors.ts'

type Tab = 'visual' | 'yaml'
interface Snapshot { text: string; config: ParsedConfigYaml }
interface Submission extends Snapshot { origin: Snapshot; baseRevision: string }

const textareaValue = (source: string) => source.replace(/\r\n?/g, '\n')

function lineCount(text: string) {
  let lines = 1
  for (let i = text.indexOf('\n'); i !== -1; i = text.indexOf('\n', i + 1)) lines++
  return lines
}

function withSourceEndings(text: string, source: string) {
  if (!source.includes('\r')) return text
  const endings = source.match(/\r\n?|\n/g)!
  if (endings.every(e => e === endings[0])) return text.replace(/\n/g, endings[0])

  // Mixed files: preserve separators by line. Insert/remove breaks at the
  // first changed line so later lines retain their original endings.
  const delta = lineCount(text) - 1 - endings.length
  let first = 0
  if (delta) {
    const previous = textareaValue(source)
    for (let i = 0; i < text.length && text[i] === previous[i]; i++) {
      if (text[i] === '\n') first++
    }
  }
  let index = 0
  return text.replace(/\n/g, (_, offset: number) => {
    const line = index++
    const original = line < first ? line : Math.max(first, line - delta)
    const ending = endings[original] ?? endings[endings.length - 1]
    // A lone CR and an adjacent LF must not collapse two lines into one.
    return ending === '\r' && text[offset + 1] === '\n' ? '\r\n' : ending
  })
}

export function useConfigYamlDraft(initial: () => ConfigYamlSource | undefined, onConflict: () => void) {
  const activeTab = ref<Tab>('visual')
  const accepted = shallowRef<ConfigYamlSource>()
  // null: a PUT reported a conflict, but the latest document has not been fetched.
  const external = shallowRef<ConfigYamlSource | null>()
  const rawYaml = ref('')
  const config = shallowRef<ParsedConfigYaml>({})
  let visualOrigin: Snapshot = { text: '', config: config.value }
  const parseError = ref<string | null>(null)
  const dirty = computed(() => accepted.value !== undefined && rawYaml.value !== accepted.value.yaml_content)

  // Textarea selection offsets refer to LF text. Keep the underlying draft
  // and the revision comparison byte-exact, including after undo or clear.
  const original = computed(() => accepted.value?.yaml_content ?? '')
  const originalText = computed(() => textareaValue(original.value))
  const editorText = computed({
    get: () => textareaValue(rawYaml.value),
    set: (text: string) => {
      const source = /[\r\n]/.test(rawYaml.value) ? rawYaml.value : original.value
      rawYaml.value = text === originalText.value ? original.value : withSourceEndings(text, source)
    },
  })
  const yamlLineCount = computed(() => lineCount(editorText.value))

  function readConfig(text: string) {
    try {
      const parsed = parseConfig(text)
      parseError.value = null
      return parsed
    } catch (err) {
      parseError.value = errorMessage(err, 'YAML 解析失败')
      throw err
    }
  }

  function loadForm(text: string) {
    config.value = readConfig(text)
    visualOrigin = { text, config: config.value }
  }

  function accept(source: ConfigYamlSource) {
    accepted.value = source
    rawYaml.value = source.yaml_content
    external.value = undefined
    try { loadForm(source.yaml_content) } catch { activeTab.value = 'yaml' }
  }

  function receive(source: ConfigYamlSource, afterConflict = false) {
    // A GET already in flight before a 409 cannot resolve that conflict.
    // An unreadable file also isn't an empty replacement for a known source.
    if ((external.value === null && !afterConflict) || (accepted.value && !source.yaml_revision)) return
    if (source.yaml_content === accepted.value?.yaml_content && source.yaml_revision === accepted.value.yaml_revision) {
      external.value = undefined
    } else if (dirty.value && rawYaml.value !== source.yaml_content) {
      external.value = source
      onConflict()
    } else {
      accept(source)
    }
  }

  watch(initial, (source) => { if (source) receive(source) }, { immediate: true })

  function selectTab(tab: Tab) {
    if (tab === activeTab.value) return
    if (tab === 'visual') loadForm(rawYaml.value)
    activeTab.value = tab
  }

  function updateForm(next: ParsedConfigYaml) {
    // Refused changes leave both views untouched. Restoring the visual
    // baseline restores its original text, not a normalized copy.
    rawYaml.value = sameConfig(visualOrigin.config, next)
      ? visualOrigin.text : applyVisualEdit(rawYaml.value, config.value, next)
    config.value = next
  }

  function rejectedStaleSave() {
    // Even an external snapshot received while this PUT was pending can be obsolete.
    external.value = null
  }

  function prepareSave(): Submission | undefined {
    if (external.value !== undefined) {
      if (!external.value || rawYaml.value !== external.value.yaml_content) throw new Error('请先复制草稿并载入最新配置，再合并修改')
      accept(external.value)
    }
    if (!dirty.value) return
    const baseRevision = accepted.value?.yaml_revision
    if (!baseRevision) throw new Error('未能读取配置版本，请刷新后再保存')
    const text = rawYaml.value
    return { text, baseRevision, config: activeTab.value === 'visual' ? config.value : readConfig(text), origin: visualOrigin }
  }

  function saved(submitted: Submission, revision: string) {
    // The PUT accepted the submitted snapshot, not any edits made since.
    accepted.value = { yaml_content: submitted.text, yaml_revision: revision }
    if (external.value?.yaml_revision === revision) external.value = undefined
    if (activeTab.value === 'visual' && visualOrigin === submitted.origin) {
      visualOrigin = { text: submitted.text, config: submitted.config }
    }
  }

  return { activeTab, external, rawYaml, editorText, yamlLineCount, config, parseError, dirty, selectTab, updateForm, accept, receive, rejectedStaleSave, prepareSave, saved }
}
