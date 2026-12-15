import { expect, test } from 'bun:test'
import { createPinia } from 'pinia'
import { createRenderer, ref } from 'vue'
import { ApiError } from '../src/api/client.ts'
import { refreshCurrentPage, refreshSuperseded } from '../src/composables/usePageRefresh.ts'
import { useKeepaliveSettings } from '../src/components/settings/useKeepaliveSettings.ts'
import type { KeepaliveConfig, UpdateKeepaliveConfigRequest } from '../src/types/keepalive.ts'

const renderer = createRenderer<object, object>({
  createElement: () => ({}), createText: () => ({}), createComment: () => ({}),
  insert() {}, remove() {}, patchProp() {}, setText() {}, setElementText() {},
  parentNode: () => null, nextSibling: () => null,
})
const initial: KeepaliveConfig = { url: '', interval: 60, allow_private: false, running: false, yaml_revision: 'a'.repeat(64) }
const later = { ...initial, interval: 90, allow_private: true, yaml_revision: 'b'.repeat(64) }
const policyOnly = { ...later, interval: initial.interval }
const settle = () => new Promise(resolve => setImmediate(resolve))

function mount() {
  const reads: { result: PromiseWithResolvers<KeepaliveConfig>; signal?: AbortSignal }[] = []
  const writes: { result: PromiseWithResolvers<KeepaliveConfig>; payload: UpdateKeepaliveConfigRequest }[] = []
  const visible = ref(true)
  const sharedRevision = ref(initial.yaml_revision)
  let form!: ReturnType<typeof useKeepaliveSettings>
  const receipts: KeepaliveConfig[] = []
  const app = renderer.createApp({ setup() {
    form = useKeepaliveSettings(() => visible.value, {
      getKeepaliveConfig(signal) {
        const result = Promise.withResolvers<KeepaliveConfig>()
        reads.push({ result, signal })
        return result.promise
      },
      updateKeepaliveConfig(payload) {
        const result = Promise.withResolvers<KeepaliveConfig>()
        writes.push({ result, payload })
        return result.promise
      },
    }, value => receipts.push(value), () => sharedRevision.value)
    return () => null
  } })
  app.use(createPinia())
  app.mount({})
  return { form, visible, reads, writes, receipts, sharedRevision, close: () => app.unmount() }
}

test('a sibling save reloads visible effective values once, never rebasing dirty fields', async () => {
  for (const dirty of [false, true]) {
    const { form, visible, sharedRevision, reads, writes, close } = mount()
    try {
      reads[0]!.result.resolve(initial); await settle()
      if (dirty) form.draft.value.interval = 72
      visible.value = false
      sharedRevision.value = later.yaml_revision
      await settle(); expect(reads).toHaveLength(1)
      visible.value = true
      await settle(); expect(reads).toHaveLength(2)
      const refresh = refreshCurrentPage()
      reads[1]!.result.resolve(later)
      expect(await refresh).toBe(true)
      expect(form.current.value).toEqual(later)
      expect(form.draft.value.interval).toBe(dirty ? 72 : 90)
      expect(form.canSave.value).toBe(!dirty)
      expect(reads).toHaveLength(2)
      expect(writes).toHaveLength(0)
    } finally { close() }
  }
})

test('no duplicate read for an acknowledged save or a refresh already getting the same revision', async () => {
  const { form, sharedRevision, reads, writes, close } = mount()
  try {
    reads[0]!.result.resolve(initial); await settle()
    form.draft.value.interval = 90
    const save = form.save()
    writes[0]!.result.resolve(later)
    await save; sharedRevision.value = later.yaml_revision
    await settle(); expect(reads).toHaveLength(1)
    const refresh = refreshCurrentPage()
    sharedRevision.value = initial.yaml_revision
    await settle(); expect(reads).toHaveLength(2)
    reads[1]!.result.resolve(initial); await refresh; await settle()
    expect(reads).toHaveLength(2)
    expect(form.draft.value.interval).toBe(60)
  } finally { close() }
})

test('visible refresh shares a pending read; hidden refresh performs no reads', async () => {
  const { form, visible, reads, close } = mount()
  try {
    const refresh = refreshCurrentPage()
    expect(reads).toHaveLength(1)
    reads[0]!.result.resolve(initial)
    expect(await refresh).toBe(true)
    const stale = refreshCurrentPage()
    visible.value = false
    expect(reads[1]!.signal?.aborted).toBe(true)
    expect(await refreshCurrentPage()).toBe(true)
    expect(reads).toHaveLength(2)
    visible.value = true
    const fresh = refreshCurrentPage()
    reads[2]!.result.resolve(later)
    expect(await fresh).toBe(true)
    reads[1]!.result.reject(new Error('late failure'))
    expect(await stale).toBe(refreshSuperseded)
    expect([form.draft.value.interval, form.problem.value, form.busy.value]).toEqual([90, '', false])
  } finally { close() }
})

test('a dirty ordinary refresh preserves the draft and cannot silently accept a new revision', async () => {
  const { form, reads, writes, close } = mount()
  try {
    reads[0]!.result.resolve(initial); await settle()
    form.draft.value.interval = 73
    const refresh = refreshCurrentPage()
    reads[1]!.result.resolve(later)
    expect(await refresh).toBe(true)
    expect(form.draft.value).toEqual({ url: '', interval: 73, allow_private: false })
    expect(form.current.value).toEqual(later)
    expect(form.canSave.value).toBe(false)
    // Reverting to the original displayed value still isn't authorization to
    // put the original settings over the new server revision.
    form.draft.value.interval = initial.interval
    await form.save()
    expect(writes).toHaveLength(0)
    const replace = form.reload()
    reads[2]!.result.resolve(later); await replace
    expect(form.draft.value).toEqual({ url: '', interval: 90, allow_private: true })
    expect(form.canSave.value).toBe(true)
  } finally { close() }
})

test('an explicit keep after 409 merges only edited fields over the latest form', async () => {
  const { form, reads, writes, receipts, close } = mount()
  try {
    reads[0]!.result.resolve(initial); await settle()
    form.draft.value.interval = 73
    const obsolete = form.save()
    writes[0]!.result.reject(new ApiError(409, 'changed'))
    await obsolete
    expect(form.problem.value).toBe('changed')
    expect(form.canSave.value).toBe(false)
    const keep = form.reload(true)
    const parallel = refreshCurrentPage()
    expect(reads).toHaveLength(2)
    reads[1]!.result.resolve(policyOnly)
    expect(await parallel).toBe(true); await keep
    expect(form.comparing.value).toBe(true)
    const saved = form.save()
    expect(writes[1]!.payload).toEqual({ url: '', interval: 73, allow_private: true, base_revision: later.yaml_revision })
    const receipt = { ...later, interval: 73, yaml_revision: 'c'.repeat(64) }
    writes[1]!.result.resolve(receipt); await saved
    expect(receipts).toEqual([receipt])
    expect(form.comparing.value).toBe(false)
  } finally { close() }
})

test('refresh waits for pending writes without replaying them; lost receipt needs explicit reload', async () => {
  const { form, reads, writes, receipts, close } = mount()
  try {
    reads[0]!.result.resolve(initial); await settle()
    form.draft.value.interval = 73
    const first = form.save(), refresh = refreshCurrentPage()
    expect(form.save()).toBeUndefined()
    expect(writes).toHaveLength(1)
    expect(reads).toHaveLength(1)
    writes[0]!.result.reject(new ApiError(0, 'timeout'))
    await first
    reads[1]!.result.resolve({ ...initial, interval: 73, yaml_revision: 'd'.repeat(64) })
    expect(await refresh).toBe(true)
    expect(form.canSave.value).toBe(false); expect(form.problem.value).toBe('timeout')
    expect(receipts).toHaveLength(0)

    const unread = form.reload(true)
    reads[2]!.result.resolve({ ...later, yaml_revision: '' }); await unread
    expect(form.canSave.value).toBe(false)
    expect(form.draft.value.interval).toBe(73)
    expect(writes).toHaveLength(1)
    const keep = form.reload(true)
    reads[3]!.result.resolve(policyOnly); await keep
    expect(form.canSave.value).toBe(true)
    expect(form.draft.value).toEqual({ url: '', interval: 73, allow_private: true })
  } finally { close() }
})

test('returning to the card after aborting the first load starts another read', async () => {
  const { form, visible, reads, close } = mount()
  try {
    visible.value = false
    expect(reads[0]!.signal?.aborted).toBe(true)
    visible.value = true
    expect(reads).toHaveLength(2)
    reads[0]!.result.resolve(later); await settle()
    expect(form.current.value).toBeNull(); expect(form.busy.value).toBe(true)
    reads[1]!.result.resolve(initial); await settle()
    expect(form.current.value).toEqual(initial)
    expect(form.canSave.value).toBe(true)
  } finally { close() }
})

test('same-field and URL/policy overlaps cannot replace server values or produce a write', async () => {
  const examples = [
    { edit: { interval: 120 }, other: { interval: 90 }, msg: '同一字段' },
    { edit: { url: 'https://local-fixture.invalid/healthz' }, other: { allow_private: true }, msg: '不能合并' },
    { edit: { allow_private: true }, other: { url: 'https://local-fixture.invalid/healthz' }, msg: '不能合并' },
  ]
  for (const { edit, other, msg } of examples) {
    const { form, reads, writes, close } = mount()
    try {
      reads[0]!.result.resolve(initial); await settle()
      Object.assign(form.draft.value, edit)
      const obsolete = form.save()
      writes[0]!.result.reject(new ApiError(409, 'changed'))
      await obsolete
      const keep = form.reload(true)
      const next = { ...initial, ...other, yaml_revision: later.yaml_revision }
      reads[1]!.result.resolve(next)
      expect(await keep).toBe(false)
      expect(form.problem.value).toContain(msg)
      expect(form.canKeep.value).toBe(false)
      expect(form.canSave.value).toBe(false)
      for (const [key, value] of Object.entries(edit)) {
        expect(form.draft.value[key as keyof typeof form.draft.value]).toBe(value)
      }
      await form.save(); expect(writes).toHaveLength(1)
      const replace = form.reload()
      reads[2]!.result.resolve(next); await replace
      expect(form.canSave.value).toBe(true)
      expect(form.draft.value).toEqual({ url: next.url, interval: next.interval, allow_private: next.allow_private })
    } finally { close() }
  }
})

test('validation failures do not force a reload before correcting a draft', async () => {
  const { form, reads, writes, close } = mount()
  try {
    reads[0]!.result.resolve(initial); await settle()
    form.draft.value.url = 'not a URL'
    const rejected = form.save()
    writes[0]!.result.reject(new ApiError(400, 'invalid URL')); await rejected
    expect(form.problem.value).toBe('invalid URL'); expect(form.canSave.value).toBe(true)
    form.draft.value.url = ''
    const corrected = form.save()
    expect(writes[1]!.payload).toEqual({ url: '', interval: 60, allow_private: false, base_revision: initial.yaml_revision })
    writes[1]!.result.resolve(initial); await corrected
    expect(reads).toHaveLength(1)
    expect(form.problem.value).toBe('')
  } finally { close() }
})

test('invalid intervals cannot submit a substitute; correction uses the original revision', async () => {
  const { form, reads, writes, close } = mount()
  try {
    reads[0]!.result.resolve(initial); await settle()
    for (const invalid of ['', '1e', '60.000000000000001', '4.9999999999999999', '86400.000000000001',
      0, -1, 4, 5.2, 86401, NaN, Infinity]) {
      form.draft.value.interval = invalid
      expect(form.canSave.value).toBeFalse()
      expect(form.save()).toBeUndefined()
      expect(writes).toHaveLength(0)
      expect(form.draft.value.interval).toBe(invalid)
    }
    form.draft.value.interval = '7.3e1'
    const save = form.save()
    expect(writes[0]!.payload).toEqual({ url: '', interval: 73, allow_private: false, base_revision: initial.yaml_revision })
    writes[0]!.result.resolve({ ...initial, interval: 73 }); await save
    expect(reads).toHaveLength(1)
  } finally { close() }
})

test('exact interval text compares by value both on refresh and on conflict recovery', async () => {
  for (const [text, unchanged] of [['0060', true], ['6.0e1', true], ['90.00', false], ['900e-1', false]] as const) {
    const { form, reads, writes, close } = mount()
    try {
      reads[0]!.result.resolve(initial); await settle()
      form.draft.value.interval = text
      const refresh = refreshCurrentPage()
      reads[1]!.result.resolve(later); await refresh
      expect(form.canSave.value).toBe(unchanged)
      if (!unchanged) {
        expect(form.canKeep.value).toBeTrue()
        const keep = form.reload(true)
        reads[2]!.result.resolve(later); await keep
      }
      const save = form.save()
      expect(writes[0]!.payload).toEqual({ url: '', interval: 90, allow_private: true, base_revision: later.yaml_revision })
      writes[0]!.result.resolve(later); await save
    } finally { close() }
  }
})

test('an unfinished interval survives a revision check and explicit keep without reopening save', async () => {
  const { form, reads, writes, close } = mount()
  try {
    reads[0]!.result.resolve(initial); await settle()
    form.draft.value.interval = ''
    const refresh = refreshCurrentPage()
    reads[1]!.result.resolve(policyOnly); await refresh
    const keep = form.reload(true)
    reads[2]!.result.resolve(policyOnly); await keep
    expect(form.draft.value).toEqual({ url: '', interval: '', allow_private: true })
    expect(form.canSave.value).toBeFalse()
    expect(form.save()).toBeUndefined()
    expect(writes).toHaveLength(0)
    form.draft.value.interval = '86400'
    const save = form.save()
    expect(writes[0]!.payload).toEqual({ url: '', interval: 86400, allow_private: true, base_revision: later.yaml_revision })
    writes[0]!.result.resolve({ ...policyOnly, interval: 86400 }); await save
  } finally { close() }
})
