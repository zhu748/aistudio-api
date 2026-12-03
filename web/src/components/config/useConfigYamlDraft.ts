import { computed, ref, shallowRef, watch } from 'vue'
import { applyVisualEdit, parseConfig, sameConfig } from './configYamlDraft.ts'
import type { ParsedConfigYaml } from './types.ts'
import type { ConfigYamlSource } from '../../types/system.ts'
import { errorMessage } from '../../utils/errors.ts'

type Tab = 'visual' | 'yaml'
interface Snapshot { text: string; config: ParsedConfigYaml }
interface Submission extends Snapshot { origin: Snapshot; baseRevision: string }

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

  return { activeTab, external, rawYaml, config, parseError, dirty, selectTab, updateForm, accept, receive, rejectedStaleSave, prepareSave, saved }
}
