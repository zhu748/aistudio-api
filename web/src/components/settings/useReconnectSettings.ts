import { computed, onMounted, ref, shallowRef, watch } from 'vue'
import { ApiError } from '@/api/client.ts'
import type { systemApi } from '@/api/system.ts'
import { useReadOwner } from '@/composables/useReadOwner.ts'
import { useTransportWrite } from '@/stores/transportWrites.ts'
import { refreshSuperseded, usePageRefresh } from '@/composables/usePageRefresh.ts'
import type { ReconnectConfig } from '@/types/system.ts'
import { errorMessage } from '@/utils/errors.ts'
import { disconnectGraceInput } from './disconnectGraceInput.ts'

type Api = Pick<typeof systemApi, 'getReconnectConfig' | 'updateReconnectConfig'>
type Receipt = 'observe' | 'keep' | 'replace'

export function useReconnectSettings(
  visible: () => boolean, api: Api, saved: () => void, yamlWrites: () => number = () => 0,
) {
  const write = useTransportWrite('reconnect')
  const current = shallowRef<ReconnectConfig | null>(null)
  const draft = ref(''), revision = ref<string | null>(null)
  const readError = ref(''), writeError = ref('')
  let baseText = ''
  const reading = ref<'card' | 'visit'>()
  const action = shallowRef<Promise<unknown> | null>(null)
  const busy = computed(() => !!reading.value || action.value !== null)
  const seconds = computed(() => disconnectGraceInput(draft.value))
  const canSave = computed(() => !!current.value?.base_revision && !!revision.value && !readError.value &&
    !busy.value && !write.tentative.value && seconds.value !== null &&
    (current.value.source === 'invalid' || seconds.value !== current.value.disconnect_grace_seconds))
  const problem = computed(() => readError.value || writeError.value || (current.value && !current.value.base_revision
    ? '无法安全地只改这个字段，请在 config.yaml 原文中编辑。'
    : current.value && revision.value !== current.value.base_revision
      ? '服务器上的断线宽限期已变化；草稿仍保留原版本。' : ''))

  const unread = computed(() => !busy.value && !current.value && !problem.value)

  // While a previous page's save is unresolved, retyping even the initial
  // value is an explicit edit against an unconfirmed baseline.
  let touched = false
  watch(draft, () => { if (!busy.value && write.tentative.value) touched = true }, { flush: 'sync' })
  watch(write.tentative, waiting => { if (!waiting) touched = false })

  function receive(data: ReconnectConfig, intent: Receipt) {
    if (!data || !Number.isInteger(data.disconnect_grace_seconds) || data.disconnect_grace_seconds < 0 ||
      data.disconnect_grace_seconds > 120 || !['default', 'yaml', 'env', 'invalid'].includes(data.source) ||
      !(data.base_revision === null || (typeof data.base_revision === 'string' && /^[a-f0-9]{64}$/.test(data.base_revision))))
      throw new Error('断线宽限期响应无效，请重新读取')
    const hadValue = !!current.value
    current.value = data
    // An ordinary read observes the file. Only a clean form or an explicit reload can adopt its revision.
    readError.value = ''
    if (intent === 'observe' && hadValue && (touched || draft.value !== baseText || writeError.value)) {
      if (write.unchecked.value && revision.value !== data.base_revision) {
        revision.value = null
        writeError.value = '宽限期已变化；请核对后读取最新版本，草稿已保留。'
      }
      return
    }
    baseText = String(data.disconnect_grace_seconds)
    if (intent !== 'keep' || !hadValue) draft.value = baseText
    revision.value = data.base_revision
    writeError.value = ''
  }

  const reads = useReadOwner()
  let visit = 0
  watch(visible, shown => {
    visit++
    // Only a toolbar read expires here. Opening, explicit recovery and
    // verification reads still own the card across category changes.
    if (!shown && reading.value === 'visit') {
      reads.cancel()
      reading.value = undefined
    }
  }, { flush: 'sync' })

  async function read(intent: Receipt, owner?: number) {
    const signal = reads.begin()
    if (!signal) return refreshSuperseded
    const version = write.revision()
    const ownsReceipt = () => write.active() && reads.owns(signal) && version === write.revision() &&
      (owner === undefined || owner === visit)
    reading.value = owner === undefined ? 'card' : 'visit'
    try {
      const data = await api.getReconnectConfig(signal)
      if (!ownsReceipt()) return refreshSuperseded
      receive(data, intent)
      write.verified()
      return true
    } catch (err) {
      if (!ownsReceipt()) return refreshSuperseded
      readError.value = errorMessage(err, '未能读取断线宽限期')
      return false
    } finally {
      if (reads.owns(signal)) reading.value = undefined
      reads.finish(signal)
    }
  }

  async function run(task: Promise<unknown>) {
    action.value = task
    try { await task } finally { action.value = null }
  }
  function reload() {
    if (write.active() && !busy.value && !write.pending.value) return run(read('keep'))
  }

  function save() {
    const base = revision.value, value = seconds.value
    if (!write.active() || !visible() || !canSave.value || value === null || !base) return
    return run(write.submit(() => api.updateReconnectConfig(value, base), data => {
      revision.value = null // An invalid receipt must not authorize another write.
      receive(data, 'replace')
      saved()
    }, err => {
      if (err instanceof ApiError && err.status === 409) revision.value = null
      writeError.value = errorMessage(err, '未能保存断线宽限期')
    }))
  }

  let verification: ReturnType<typeof read> | undefined
  onMounted(() => { void read('observe') })
  watch([visible, write.revision, yamlWrites], async ([shown, version, yaml], [, prior, previous]) => {
    // A YAML edit also invalidates hidden cards. A detached field save
    // only needs a read when the user can see the replacement card.
    const checkField = shown && write.unchecked.value && (prior !== version || !verification)
    if (yaml === previous && !checkField) return
    if (action.value) await action.value
    if (!write.active() || version !== write.revision() || yaml !== yamlWrites()) return
    const task = read('observe')
    verification = task
    await task
    if (verification === task) verification = undefined
  })
  usePageRefresh(async () => {
    if (!visible()) return
    const owner = visit
    // A refresh during a save or an explicit reload must observe its result, never supersede it.
    if (action.value) await action.value
    if (!write.active() || owner !== visit) return refreshSuperseded
    // A verification already observes the write and remains valid across visits.
    const result = await (verification ?? read('observe', owner))
    return owner === visit ? result : refreshSuperseded
  })
  return { current, draft, busy, pending: write.pending, problem, unread, seconds, canSave, reload, save }
}
