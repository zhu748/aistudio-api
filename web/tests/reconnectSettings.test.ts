import { expect, test } from 'bun:test'
import { createPinia } from 'pinia'
import { createRenderer, ref } from 'vue'
import { ApiError } from '../src/api/client.ts'
import { refreshCurrentPage, refreshSuperseded } from '../src/composables/usePageRefresh.ts'
import { useReconnectSettings } from '../src/components/settings/useReconnectSettings.ts'
import type { ReconnectConfig } from '../src/types/system.ts'

const renderer = createRenderer<object, object>({
  createElement: () => ({}), createText: () => ({}), createComment: () => ({}),
  insert() {}, remove() {}, patchProp() {}, setText() {}, setElementText() {},
  parentNode: () => null, nextSibling: () => null,
})
const receipt = (seconds: number, version: string, source: ReconnectConfig['source'] = 'yaml'): ReconnectConfig =>
  ({ disconnect_grace_seconds: seconds, base_revision: version.repeat(64), source })

function mount() {
  const reads: PromiseWithResolvers<ReconnectConfig>[] = []
  const writes: { value: number; revision: string; ack: PromiseWithResolvers<ReconnectConfig> }[] = []
  const visible = ref(true), yamlWrites = ref(0)
  const signals: (AbortSignal | undefined)[] = []
  let form!: ReturnType<typeof useReconnectSettings>, saves = 0
  const app = renderer.createApp({ setup() {
    form = useReconnectSettings(() => visible.value, {
      getReconnectConfig(signal) {
        signals.push(signal)
        const r = Promise.withResolvers<ReconnectConfig>(); reads.push(r); return r.promise
      },
      updateReconnectConfig(value, revision) {
        const ack = Promise.withResolvers<ReconnectConfig>(); writes.push({ value, revision, ack }); return ack.promise
      },
    }, () => { saves++ }, () => yamlWrites.value)
    return () => null
  } })
  app.use(createPinia())
  app.mount({})
  return { form, visible, reads, writes, signals, yamlWrites, saves: () => saves, close: () => app.unmount() }
}
const initial = receipt(30, 'a', 'default'), latest = receipt(87, 'b')
const settled = () => new Promise(resolve => setTimeout(resolve, 0))

test('only visible refreshes read the dedicated value; a superseded mount cannot undo it', async () => {
  for (const lateFailure of [false, true]) {
    const { form, visible, reads, writes, close } = mount()
    try {
      expect(reads).toHaveLength(1)
      visible.value = false; expect(await refreshCurrentPage()).toBe(true); expect(reads).toHaveLength(1)
      visible.value = true; const fresh = refreshCurrentPage()
      expect(form.busy.value).toBe(true); reads[1]!.resolve(receipt(0, 'c'))
      expect(await fresh).toBe(true)
      if (lateFailure) reads[0]!.reject(new Error('old error')); else reads[0]!.resolve(initial)
      await settled()
      expect([form.current.value?.disconnect_grace_seconds, form.draft.value, form.problem.value]).toEqual([0, '0', ''])
      expect(writes).toHaveLength(0)
    } finally { close() }
  }
})

test('a late ordinary read belongs to its original transport visit, even after returning', async () => {
  for (const fail of [false, true]) for (const returnFirst of [false, true]) {
    const { form, visible, reads, writes, close } = mount()
    try {
      reads[0]!.resolve(initial); await settled()
      const old = refreshCurrentPage(); visible.value = false
      if (returnFirst) visible.value = true
      if (fail) reads[1]!.reject(new ApiError(503, 'old failure')); else reads[1]!.resolve(latest)
      expect(await old).toBe(refreshSuperseded)
      if (!returnFirst) visible.value = true
      expect([form.current.value, form.draft.value, form.problem.value, form.busy.value]).toEqual([initial, '30', '', false])
      expect(reads).toHaveLength(2); expect(writes).toHaveLength(0)
      const fresh = refreshCurrentPage(); reads[2]!.resolve(receipt(120, 'c')); expect(await fresh).toBe(true)
      expect([form.current.value?.disconnect_grace_seconds, form.draft.value]).toEqual([120, '120'])
    } finally { close() }
  }
})

test('an uninitialized card offers an explicit retry when both opening reads no longer own it', async () => {
  for (const mountFirst of [true, false]) for (const mountFails of [true, false]) for (const fail of [true, false]) {
    const { form, visible, reads, writes, close } = mount()
    try {
      expect(form.unread.value).toBe(false)
      const old = refreshCurrentPage(); visible.value = false; visible.value = true
      const finishMount = () => mountFails ? reads[0]!.reject(new ApiError(503, 'old mount')) : reads[0]!.resolve(initial)
      if (mountFirst) { finishMount(); await settled() }
      if (fail) reads[1]!.reject(new ApiError(503, 'old failure')); else reads[1]!.resolve(latest)
      expect(await old).toBe(refreshSuperseded)
      if (!mountFirst) { finishMount(); await settled() }
      expect([form.current.value, form.draft.value, form.problem.value, form.unread.value]).toEqual([null, '', '', true])
      expect(reads).toHaveLength(2); expect(writes).toHaveLength(0)
      const manual = form.reload(); expect(reads).toHaveLength(3); expect(form.unread.value).toBe(false)
      reads[2]!.resolve(receipt(120, 'c')); await manual
      expect([form.current.value?.disconnect_grace_seconds, form.draft.value, form.unread.value]).toEqual([120, '120', false])
      expect(writes).toHaveLength(0)
    } finally { close() }
  }
})

test('dirty text retains its original write version across repeated observations, until explicit reload', async () => {
  for (const raw of ['51', '0051', '', ' 51']) {
    const { form, reads, writes, saves, close } = mount()
    try {
      reads[0]!.resolve(initial); await settled(); form.draft.value = raw
      for (const n of [1, 2]) {
        const refresh = refreshCurrentPage(); reads[n]!.resolve(latest); expect(await refresh).toBe(true)
        expect([form.current.value, form.draft.value]).toEqual([latest, raw])
      }
      if (!form.canSave.value) { expect(['', ' 51']).toContain(raw); continue }
      const failed = form.save()
      expect([writes[0]!.value, writes[0]!.revision]).toEqual([51, initial.base_revision!])
      const during = refreshCurrentPage(); expect(reads).toHaveLength(3)
      writes[0]!.ack.reject(new ApiError(409, 'changed')); await failed
      reads[3]!.resolve(latest); expect(await during).toBe(true)
      expect([form.canSave.value, form.problem.value, form.draft.value]).toEqual([false, 'changed', raw])
      const explicit = form.reload(), after = refreshCurrentPage(); expect(reads).toHaveLength(5)
      reads[4]!.resolve(latest); await explicit
      reads[5]!.resolve(latest); expect(await after).toBe(true)
      expect([form.canSave.value, form.draft.value]).toEqual([true, raw])
      const saved = form.save(); expect(writes[1]!.revision).toBe(latest.base_revision!)
      writes[1]!.ack.resolve(receipt(51, 'c')); await saved
      expect([saves(), form.draft.value, form.canSave.value]).toEqual([1, '51', false])
    } finally { close() }
  }
})

test('failed or malformed reads do not replace the last confirmed value or allow a write', async () => {
  const { form, reads, writes, close } = mount()
  try {
    reads[0]!.resolve(initial); await settled(); form.draft.value = '120'
    for (const [i, bad] of [new ApiError(503, 'unavailable'), {}, { ...latest, disconnect_grace_seconds: 1.5 },
      { ...latest, source: 'other' }, { ...latest, base_revision: 0 }].entries()) {
      const job = refreshCurrentPage()
      if (bad instanceof Error) reads[i + 1]!.reject(bad)
      else reads[i + 1]!.resolve(bad as ReconnectConfig)
      expect(await job).toBe(false); expect(form.problem.value).toBeTruthy()
      expect([form.current.value, form.draft.value, form.canSave.value]).toEqual([initial, '120', false])
      await form.save(); expect(writes).toHaveLength(0)
    }
    const job = refreshCurrentPage(); reads.at(-1)!.resolve(latest); expect(await job).toBe(true)
    const saving = form.save(); expect(writes[0]!.revision).toBe(initial.base_revision!)
    writes[0]!.ack.reject(new ApiError(503, 'write failed')); await saving
    expect([form.draft.value, form.canSave.value, form.problem.value]).toEqual(['120', true, 'write failed'])
  } finally { close() }
})

test('refresh queues behind a write, but not after the originating tab or mount is gone', async () => {
  for (const next of ['stay', 'other tab', 'round trip', 'unmount']) {
    const { form, visible, reads, writes, saves, close } = mount()
    try {
      reads[0]!.resolve(initial); await settled(); form.draft.value = '17'
      const saving = form.save(), waiting = refreshCurrentPage()
      await form.save(); expect(writes).toHaveLength(1); expect(reads).toHaveLength(1)
      if (next === 'unmount') close()
      else if (next !== 'stay') { visible.value = false; if (next === 'round trip') visible.value = true }
      writes[0]!.ack.resolve(receipt(17, 'c')); await saving
      if (next === 'stay') {
        expect(reads).toHaveLength(2); reads[1]!.resolve(latest); expect(await waiting).toBe(true)
        expect([form.draft.value, form.current.value]).toEqual(['87', latest])
      } else {
        expect(await waiting).toBe(refreshSuperseded); expect(reads).toHaveLength(1)
      }
      expect(saves()).toBe(next === 'unmount' ? 0 : 1)
    } finally { if (next !== 'unmount') close() }
  }
})

test('leaving retires a toolbar read immediately, even if it ignores cancellation during the next save', async () => {
  for (const fail of [false, true]) {
    const { form, visible, reads, writes, signals, close } = mount()
    try {
      reads[0]!.resolve(initial); await settled()
      form.draft.value = '0051'
      const old = refreshCurrentPage()
      expect(form.busy.value).toBeTrue()
      visible.value = false; visible.value = true
      expect(signals[1]?.aborted).toBeTrue()
      expect([form.busy.value, form.draft.value, form.canSave.value]).toEqual([false, '0051', true])
      const saving = form.save()
      expect([writes[0]?.value, writes[0]?.revision]).toEqual([51, initial.base_revision])
      if (fail) reads[1]!.reject(new Error('late failure')); else reads[1]!.resolve(latest)
      expect(await old).toBe(refreshSuperseded)
      expect([form.busy.value, form.current.value, form.problem.value]).toEqual([true, initial, ''])
      writes[0]!.ack.resolve(receipt(51, 'c')); await saving
      expect([form.draft.value, reads.length, writes.length]).toEqual(['51', 2, 1])
    } finally { close() }
  }
})

test('a cancelled refresh cannot unlock a newer read; explicit recovery follows the card', async () => {
  const { form, visible, reads, signals, close } = mount()
  try {
    reads[0]!.resolve(initial); await settled()
    form.draft.value = '42'
    const old = refreshCurrentPage()
    visible.value = false; visible.value = true
    expect(form.busy.value).toBeFalse()
    const fresh = refreshCurrentPage()
    reads[1]!.resolve(latest); expect(await old).toBe(refreshSuperseded)
    expect(form.busy.value).toBeTrue()
    reads[2]!.reject(new Error('failed')); expect(await fresh).toBeFalse()
    expect([form.canSave.value, form.problem.value]).toEqual([false, 'failed'])
    const retry = form.reload()
    visible.value = false; visible.value = true
    expect([signals[3]?.aborted, form.busy.value]).toEqual([false, true])
    reads[3]!.resolve(latest); await retry
    expect([form.current.value, form.draft.value, form.canSave.value]).toEqual([latest, '42', true])
  } finally { close() }
})

test('opening and post-YAML reads survive category changes, including a joined toolbar refresh', async () => {
  const { form, visible, reads, signals, yamlWrites, close } = mount()
  try {
    visible.value = false; visible.value = true
    expect([signals[0]?.aborted, form.busy.value]).toEqual([false, true])
    reads[0]!.resolve(initial); await settled()
    yamlWrites.value++; await settled()
    const joined = refreshCurrentPage()
    visible.value = false; visible.value = true
    expect([reads.length, signals[1]?.aborted, form.busy.value]).toEqual([2, false, true])
    reads[1]!.resolve(latest); expect(await joined).toBe(refreshSuperseded)
    expect([form.current.value, form.draft.value, form.busy.value]).toEqual([latest, '87', false])
  } finally { close() }
})
