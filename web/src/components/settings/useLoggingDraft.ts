import { computed, ref, shallowReactive, shallowRef } from 'vue'
import type { UpdateLoggingConfigRequest, UpdateLoggingConfigResponse } from '@/types/system.ts'
import { integerInput } from './integerInput.ts'

type LoggingConfig = Partial<UpdateLoggingConfigResponse>

// Match Go's strings.TrimSpace for blank input; leave nonblank paths to the server.
const blankDirectory = (text: string) => /^\p{White_Space}*$/u.test(text)

function formValues(cfg: LoggingConfig) {
  return {
    level: cfg.log_level || 'INFO',
    dump_requests: Boolean(cfg.dump_requests),
    dump_to_file: Boolean(cfg.dump_to_file),
    // Unset on the server is valid and distinct from an unfinished edit ('').
    dump_dir: cfg.dump_dir && !blankDirectory(cfg.dump_dir) ? cfg.dump_dir : undefined,
    upstream_snapshot_keep: String(cfg.upstream_snapshot_keep ?? 10),
  }
}

type Form = ReturnType<typeof formValues>
type Field = keyof Form
type ServerField = Field | 'debug_env_active'

const parseSnapshotKeep = (raw: string) => integerInput(raw, 0, 1000)

export function useLoggingDraft(initial: LoggingConfig) {
  const accepted = shallowRef(formValues(initial))
  const local = shallowReactive<Partial<Form>>({})
  const afterSubmit = shallowReactive<Partial<Form>>({})
  const form = computed<Readonly<Form>>(() => ({ ...accepted.value, ...local, ...afterSubmit }))
  const directoryInvalid = computed(() => {
    const dir = form.value.dump_dir
    return dir !== undefined && blankDirectory(dir)
  })
  const debugEnvActive = ref(Boolean(initial.debug_env_active))
  // Keep the numeric comparison in the normal per-field merge, but don't
  // feed its canonical value back to the browser between keystrokes.
  const snapshotEdit = shallowRef<{ text: string; invalid: boolean; cleared: boolean }>()
  let changedByRead: Set<ServerField> | undefined

  function edit<K extends Field>(key: K, value: Form[K]) {
    // During a PUT, undo against what the field would show *now* without the
    // later edit: a clean field may already be displaying a newer refresh.
    const target = changedByRead ? afterSubmit : local
    const base = (changedByRead ? local[key] : undefined) ?? accepted.value[key]
    if (value === base) delete target[key]
    else target[key] = value
  }

  function undoDirectory() {
    if (!changedByRead) delete local.dump_dir
  }

  function inputSnapshotKeep(value: string | number | null) {
    const text = String(value ?? '')
    const keep = parseSnapshotKeep(text)
    edit('upstream_snapshot_keep', String(keep ?? text))
    // Both empty and badInput block saving. Only an actual clear offers a reset.
    snapshotEdit.value = { text, invalid: keep === undefined, cleared: value === null }
  }

  function editSnapshotKeep(value: string | number | null) {
    // Only an explicit reset, not deleting the last digit, requests the default.
    inputSnapshotKeep(value ?? 10)
  }

  function receive(cfg: LoggingConfig, saved = false) {
    const previousKeep = form.value.upstream_snapshot_keep
    const next = formValues(cfg)
    function serverValue<T>(key: ServerField, previous: T, incoming: T): T {
      if (!saved && previous !== incoming) changedByRead?.add(key)
      // No orderable PUT revision: retain a changed read until the parent's
      // post-save GET settles which write actually came last.
      return saved && changedByRead?.has(key) ? previous : incoming
    }
    function merge<K extends Field>(key: K) {
      const incoming = next[key]
      next[key] = serverValue(key, accepted.value[key], incoming)
      if (saved) {
        delete local[key] // Accepted submission (e.g. a normalized directory).
        const later = afterSubmit[key]
        // A later edit matching only one of two conflicting receipts isn't
        // confirmed; retain it until an authoritative read agrees.
        if (later !== undefined && (later !== incoming || later !== next[key])) local[key] = later
        delete afterSubmit[key]
      } else if (local[key] === incoming) {
        delete local[key]
      }
    }
    for (const key of Object.keys(next) as Field[]) merge(key)
    accepted.value = next
    if (previousKeep !== form.value.upstream_snapshot_keep) snapshotEdit.value = undefined
    debugEnvActive.value = serverValue('debug_env_active', debugEnvActive.value, Boolean(cfg.debug_env_active))
  }

  function beginSave(): UpdateLoggingConfigRequest | undefined {
    if (directoryInvalid.value) throw new Error('请输入附加日志文件目录')
    if (!Object.keys(local).length) return
    // GET includes effective environment values and the resolved directory.
    // Only the pending edits belong in the write, never the whole display form.
    const { upstream_snapshot_keep, ...fields } = local
    const payload: UpdateLoggingConfigRequest = fields
    if (upstream_snapshot_keep !== undefined) {
      const keep = parseSnapshotKeep(upstream_snapshot_keep)
      if (keep === undefined) {
        throw new Error('上游快照保留条数必须是 0-1000 之间的整数')
      }
      payload.upstream_snapshot_keep = keep
    }
    changedByRead = new Set()
    return payload
  }

  function endSave() {
    changedByRead = undefined
    // On failure there was no receipt to fold later edits into the draft.
    for (const key of Object.keys(afterSubmit) as Field[]) {
      const value = afterSubmit[key]
      if (value !== undefined) edit(key, value)
      delete afterSubmit[key]
    }
  }

  return {
    form, debugEnvActive, edit, directoryInvalid, undoDirectory,
    editSnapshotKeep, snapshotEdit, inputSnapshotKeep, receive, beginSave, endSave,
  }
}
