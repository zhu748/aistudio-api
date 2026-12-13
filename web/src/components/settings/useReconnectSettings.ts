import { computed, onMounted, onScopeDispose, ref, shallowRef, watch } from 'vue'
import { ApiError } from '@/api/client.ts'
import type { systemApi } from '@/api/system.ts'
import { useLatest } from '@/composables/useLatest.ts'
import { refreshSuperseded, usePageRefresh } from '@/composables/usePageRefresh.ts'
import type { ReconnectConfig } from '@/types/system.ts'
import { errorMessage } from '@/utils/errors.ts'
import { disconnectGraceInput } from './disconnectGraceInput.ts'

type Api = Pick<typeof systemApi, 'getReconnectConfig' | 'updateReconnectConfig'>
type Receipt = 'observe' | 'keep' | 'replace'

export function useReconnectSettings(
  visible: () => boolean, api: Api, saved: () => void, yamlWrites: () => number = () => 0,
) {
  const current = shallowRef<ReconnectConfig | null>(null)
  const draft = ref(''), revision = ref<string | null>(null)
  const readError = ref(''), writeError = ref('')
  let baseText = ''
  const reading = ref(false)
  const action = shallowRef<Promise<unknown> | null>(null)
  const busy = computed(() => reading.value || action.value !== null)
  const seconds = computed(() => disconnectGraceInput(draft.value))
  const canSave = computed(() => !!current.value?.base_revision && !!revision.value && !readError.value && !busy.value &&
    seconds.value !== null && (current.value.source === 'invalid' || seconds.value !== current.value.disconnect_grace_seconds))
  const problem = computed(() => readError.value || writeError.value || (current.value && !current.value.base_revision
    ? '无法安全地只改这个字段，请在 config.yaml 原文中编辑。'
    : current.value && revision.value !== current.value.base_revision
      ? '服务器上的断线宽限期已变化；草稿仍保留原版本。' : ''))

  const unread = computed(() => !busy.value && !current.value && !problem.value)

  function receive(data: ReconnectConfig, intent: Receipt) {
    if (!data || !Number.isInteger(data.disconnect_grace_seconds) || data.disconnect_grace_seconds < 0 ||
      data.disconnect_grace_seconds > 120 || !['default', 'yaml', 'env', 'invalid'].includes(data.source) ||
      !(data.base_revision === null || (typeof data.base_revision === 'string' && /^[a-f0-9]{64}$/.test(data.base_revision))))
      throw new Error('断线宽限期响应无效，请重新读取')
    const hadValue = !!current.value
    current.value = data
    // An ordinary read observes the file. Only a clean form or an explicit reload can adopt its revision.
    readError.value = ''
    if (intent === 'observe' && hadValue && (draft.value !== baseText || writeError.value)) return
    baseText = String(data.disconnect_grace_seconds)
    if (intent !== 'keep' || !hadValue) draft.value = baseText
    revision.value = data.base_revision
    writeError.value = ''
  }

  const reads = useLatest()
  let active = true, visit = 0
  watch(visible, () => { visit++ }, { flush: 'sync' })
  onScopeDispose(() => { active = false; reads.invalidate() })

  async function read(intent: Receipt, owner?: number) {
    const latest = reads.begin()
    const ownsReceipt = () => latest() && (owner === undefined || owner === visit)
    reading.value = true
    try {
      const data = await api.getReconnectConfig()
      if (!ownsReceipt()) return refreshSuperseded
      receive(data, intent)
      return true
    } catch (err) {
      if (!ownsReceipt()) return refreshSuperseded
      readError.value = errorMessage(err, '未能读取断线宽限期')
      return false
    } finally { if (latest()) reading.value = false }
  }

  async function run(task: Promise<unknown>) {
    action.value = task
    try { await task } finally { action.value = null }
  }
  function reload() { if (active && !busy.value) return run(read('keep')) }

  async function write(value: number, base: string) {
    try {
      const data = await api.updateReconnectConfig(value, base)
      if (!active) return
      revision.value = null // An invalid receipt must not authorize another write.
      receive(data, 'replace')
      saved()
    } catch (err) {
      if (!active) return
      if (err instanceof ApiError && err.status === 409) revision.value = null
      writeError.value = errorMessage(err, '未能保存断线宽限期')
    }
  }
  function save() {
    if (active && canSave.value && seconds.value !== null && revision.value)
      return run(write(seconds.value, revision.value))
  }

  onMounted(() => { void read('observe') })
  watch(yamlWrites, async version => {
    // A document write can affect the card even while hidden. Keep
    // its own draft and field revision; only the dedicated GET can rebase it.
    if (action.value) await action.value
    if (active && version === yamlWrites()) await run(read('observe'))
  })
  usePageRefresh(async () => {
    if (!visible()) return
    const owner = visit
    // A refresh during a save or an explicit reload must observe its result, never supersede it.
    if (action.value) await action.value
    if (!active || owner !== visit) return refreshSuperseded
    const result = await read('observe', owner)
    return owner === visit ? result : refreshSuperseded
  })
  return { current, draft, busy, problem, unread, seconds, canSave, reload, save }
}
