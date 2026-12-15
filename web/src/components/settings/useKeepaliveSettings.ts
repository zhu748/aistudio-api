import { computed, onMounted, ref, shallowReactive, shallowRef, watch } from 'vue'
import { usePageRefresh, refreshSuperseded } from '@/composables/usePageRefresh.ts'
import { useTransportWrite } from '@/stores/transportWrites.ts'
import { useReadOwner } from '@/composables/useReadOwner.ts'
import { ApiError } from '@/api/client.ts'
import type { systemApi } from '@/api/system.ts'
import type { KeepaliveConfig } from '@/types/keepalive.ts'
import { errorMessage } from '@/utils/errors.ts'
import { integerInput } from './integerInput.ts'

type Api = Pick<typeof systemApi, 'getKeepaliveConfig' | 'updateKeepaliveConfig'>
type Draft = { url: string; interval: number | string; allow_private: boolean }
type Intent = 'observe' | 'keep' | 'replace'

function sameDraft(a: Draft, b: Draft) {
  return a.url === b.url && a.interval === b.interval && a.allow_private === b.allow_private
}

export function useKeepaliveSettings(
  visible: () => boolean,
  api: Api,
  saved: (value: KeepaliveConfig) => void,
  sharedRevision: () => string | null | undefined,
) {
  const write = useTransportWrite('keepalive')
  const current = shallowRef<KeepaliveConfig | null>(null)
  const base = shallowRef<KeepaliveConfig | null>(null)
  const draft = ref<Draft>({ url: '', interval: 60, allow_private: false })
  const comparing = ref(false)
  const readError = ref('')
  const writeError = shallowRef<{ message: string; needsRead: boolean }>()
  const reading = ref(false), saving = ref(false)
  const busy = computed(() => reading.value || saving.value)
  // A user can deliberately restore the displayed value while an older
  // page is saving. Include these edits in the normal overlap checks.
  const keys = ['url', 'interval', 'allow_private'] as const
  const touched = shallowReactive(new Set<keyof Draft>())
  for (const key of keys) {
    watch(() => draft.value[key], () => {
      if (!busy.value && write.tentative.value) touched.add(key)
    }, { flush: 'sync' })
  }
  watch(write.pending, pending => { if (!pending && !write.unchecked.value) touched.clear() })
  // Keep the native input text until validation; compare exact equivalents
  // (e.g. 0060 and 60) by value when deciding which edits survive a read.
  const seconds = computed(() => integerInput(String(draft.value.interval), 5, 86400))
  const draftValue = (key: keyof Draft) => key === 'interval' ? seconds.value : draft.value[key]
  const edited = (key: keyof Draft) => touched.has(key) || draftValue(key) !== base.value?.[key]
  const dirty = computed(() => !!base.value && keys.some(edited))
  const conflict = computed(() => {
    const a = base.value, b = current.value, d = draft.value
    if (!a || !b) return ''
    // URL and private-target policy must not be assembled from independent edits.
    if ((edited('url') && b.allow_private !== a.allow_private && d.url !== b.url) ||
      (edited('allow_private') && b.url !== a.url && d.allow_private !== b.allow_private)) {
      return '保活地址与私网选项被分别修改，不能合并。请载入最新值后重新编辑。'
    }
    if (keys.some(key =>
      edited(key) && b[key] !== a[key] && draftValue(key) !== b[key])) {
      return '同一字段在服务器和草稿中有不同改动。请载入最新值后重新编辑。'
    }
    return ''
  })
  const stale = computed(() => !!current.value && !!base.value &&
    (current.value.yaml_revision !== base.value.yaml_revision || !sameDraft(current.value, base.value)))
  const problem = computed(() => readError.value || conflict.value || writeError.value?.message ||
    (stale.value ? '服务器保活配置有更新' : ''))
  const revisionReady = computed(() => !!base.value && !busy.value && !write.tentative.value &&
    !readError.value && !stale.value && !writeError.value?.needsRead)
  const canSave = computed(() => revisionReady.value && seconds.value !== undefined)
  const canKeep = computed(() => !!base.value && !conflict.value)
  const reads = useReadOwner()
  let visit = 0
  let pendingWrite: Promise<void> | undefined
  let pendingRead: ReturnType<typeof readNow> | undefined
  function cancelRead() {
    reads.cancel()
    pendingRead = undefined
    reading.value = false
  }
  watch(write.revision, () => {
    cancelRead() // A read started before the write settled cannot verify it.
    if (visible() && write.active()) void read('observe')
  })
  watch(visible, shown => {
    visit++
    if (!shown) cancelRead()
    else if (write.unchecked.value || (!current.value && !readError.value)) {
      void read('observe') // A visit can cancel the first load before it got any values.
    }
  }, { flush: 'sync' })
  // Keepalive uses the whole document's revision, not a field revision.
  // Re-read its effective values after a sibling edit; never copy the new
  // revision into a draft. A page refresh may already have fetched the value.
  let observedRevision = sharedRevision()
  watch([visible, sharedRevision], async ([shown, revision]) => {
    if (!shown || !revision || revision === observedRevision) return
    const owner = visit
    if (pendingWrite) await pendingWrite
    if (pendingRead) await pendingRead
    if (!write.active() || owner !== visit || sharedRevision() !== revision || readError.value) return
    if (current.value && current.value.yaml_revision !== revision) await read('observe')
    if (owner === visit) observedRevision = revision
  })

  function receive(next: KeepaliveConfig, intent: Intent) {
    if (!next || typeof next.yaml_revision !== 'string' || !/^[a-f0-9]{64}$/.test(next.yaml_revision) ||
      typeof next.url !== 'string' || !Number.isInteger(next.interval) || typeof next.allow_private !== 'boolean') {
      throw new Error('未能读取有效的保活配置版本，请重新读取')
    }
    current.value = next
    readError.value = ''
    if (intent === 'observe' && !write.pending.value) {
      for (const key of touched) if (next[key] === base.value?.[key]) touched.delete(key)
    }
    if (intent === 'observe' && (dirty.value || writeError.value?.needsRead)) return true
    if (intent === 'keep' && conflict.value) return false

    // The endpoint takes all three fields. Never rebase a draft by only
    // swapping the revision: that would put untouched old values back.
    const previous = intent === 'keep' ? base.value : null
    const form = draft.value
    draft.value = {
      url: previous && edited('url') ? form.url : next.url,
      interval: previous && edited('interval') ? form.interval : next.interval,
      allow_private: previous && edited('allow_private') ? form.allow_private : next.allow_private,
    }
    touched.clear()
    base.value = next
    comparing.value = !!previous
    writeError.value = undefined
    return true
  }

  async function readNow(intent: Intent) {
    const signal = reads.begin()
    if (!signal) return refreshSuperseded
    const version = write.revision()
    const owns = () => write.active() && reads.owns(signal) && version === write.revision()
    reading.value = true
    try {
      const value = await api.getKeepaliveConfig(signal)
      if (!owns()) return refreshSuperseded
      const accepted = receive(value, intent)
      write.verified()
      return accepted
    } catch (err) {
      if (!owns()) return refreshSuperseded
      readError.value = errorMessage(err, '获取保活配置失败')
      return false
    } finally {
      if (reads.owns(signal)) reading.value = false
      reads.finish(signal)
    }
  }

  function read(intent: Intent) {
    if (pendingRead) return pendingRead
    const task = readNow(intent)
    pendingRead = task
    void task.then(() => { if (pendingRead === task) pendingRead = undefined })
    return task
  }

  function reload(keep = false) {
    if (write.active() && visible() && !busy.value && !write.pending.value && (!keep || canKeep.value))
      return read(keep ? 'keep' : 'replace')
  }

  function save() {
    const interval = seconds.value
    if (!write.active() || !visible() || !canSave.value || interval === undefined || !base.value) return
    const payload = { ...draft.value, interval, base_revision: base.value.yaml_revision }
    saving.value = true
    pendingWrite = write.submit(() => api.updateKeepaliveConfig(payload), value => {
      receive(value, 'replace')
      saved(value)
    }, err => {
      // The endpoint returns 400 only for validation before committing.
      writeError.value = {
        message: errorMessage(err, '未能确认保活配置保存结果'),
        needsRead: !(err instanceof ApiError && err.status === 400),
      }
      comparing.value = false
    }).finally(() => {
      pendingWrite = undefined
      saving.value = false
    })
    return pendingWrite
  }

  onMounted(() => { if (visible()) void read('observe') })
  usePageRefresh(async () => {
    if (!visible()) return
    const owner = visit
    if (pendingWrite) await pendingWrite
    if (!write.active() || visit !== owner) return refreshSuperseded
    return read('observe')
  })

  return { current, draft, comparing, problem, busy, pending: write.pending, seconds, revisionReady, canSave, canKeep, reload, save }
}
