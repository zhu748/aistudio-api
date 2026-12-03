import { computed, ref, shallowRef, watch } from 'vue'
import { applyVisualEdit, parseConfig, sameConfig } from './configYamlDraft.ts'
import type { ParsedConfigYaml } from './types.ts'
import { errorMessage } from '../../utils/errors.ts'

type Tab = 'visual' | 'yaml'
interface Snapshot { text: string; config: ParsedConfigYaml }
interface Submission extends Snapshot { origin: Snapshot }

export function useConfigYamlDraft(initial: () => string | undefined, onConflict: () => void) {
  const activeTab = ref<Tab>('visual')
  const acceptedYaml = ref<string>()
  const externalYaml = ref<string>()
  const rawYaml = ref('')
  const config = shallowRef<ParsedConfigYaml>({})
  let visualOrigin: Snapshot = { text: '', config: config.value }
  const parseError = ref<string | null>(null)
  const dirty = computed(() => acceptedYaml.value !== undefined && rawYaml.value !== acceptedYaml.value)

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

  function accept(text: string) {
    acceptedYaml.value = rawYaml.value = text
    externalYaml.value = undefined
    try { loadForm(text) } catch { activeTab.value = 'yaml' }
  }

  watch(initial, (val) => {
    if (val === undefined) return
    if (val === acceptedYaml.value) {
      externalYaml.value = undefined
    } else if (dirty.value && rawYaml.value !== val) {
      externalYaml.value = val
      onConflict()
    } else {
      accept(val)
    }
  }, { immediate: true })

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

  function prepareSave(): Submission | undefined {
    if (externalYaml.value !== undefined) {
      if (rawYaml.value !== externalYaml.value) throw new Error('请先复制草稿并载入最新配置，再合并修改')
      accept(externalYaml.value)
    }
    if (!dirty.value) return
    const text = rawYaml.value
    return { text, config: activeTab.value === 'visual' ? config.value : readConfig(text), origin: visualOrigin }
  }

  function saved(submitted: Submission) {
    // The PUT accepted the submitted snapshot, not any edits made since.
    acceptedYaml.value = submitted.text
    if (externalYaml.value === submitted.text) externalYaml.value = undefined
    if (activeTab.value === 'visual' && visualOrigin === submitted.origin) {
      visualOrigin = { text: submitted.text, config: submitted.config }
    }
  }

  return { activeTab, externalYaml, rawYaml, config, parseError, dirty, selectTab, updateForm, accept, prepareSave, saved }
}
