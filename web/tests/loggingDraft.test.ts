import { expect, test } from 'bun:test'
import { defaultSnapshotKeep, useLoggingDraft } from '../src/components/settings/useLoggingDraft.ts'

const initial = {
  log_level: 'INFO', dump_requests: false, dump_to_file: false,
  dump_dir: '/data/old', upstream_snapshot_keep: 17, debug_env_active: false,
}

test('refresh merges fields independently; matching or reverted edits become clean', () => {
  const d = useLoggingDraft(initial)
  d.edit('upstream_snapshot_keep', '42')
  d.edit('dump_to_file', true)
  d.edit('dump_to_file', false)
  d.receive({ ...initial, log_level: 'WARNING', dump_to_file: true, debug_env_active: true })
  expect(d.form.value).toEqual({
    level: 'WARNING', dump_to_file: true, dump_requests: false,
    dump_dir: '/data/old', upstream_snapshot_keep: '42',
  })
  expect(d.debugEnvActive.value).toBe(true)
  d.receive({ ...initial, upstream_snapshot_keep: 42 })
  d.receive({ ...initial, upstream_snapshot_keep: 0 })
  expect(d.form.value.upstream_snapshot_keep).toBe('0')
  expect(d.debugEnvActive.value).toBe(false)
})

test('refresh, PUT acknowledgment and parent reload preserve edits after dispatch', () => {
  const d = useLoggingDraft(initial)
  d.edit('level', 'WARNING')
  d.edit('dump_requests', true)
  d.edit('dump_dir', 'submitted')
  d.edit('upstream_snapshot_keep', '42')
  const sent = d.beginSave()
  d.edit('level', 'ERROR')
  d.edit('dump_requests', false)
  d.edit('upstream_snapshot_keep', '17') // Explicit reversion to the pre-save value.
  expect(sent).toEqual({ level: 'WARNING', dump_requests: true, dump_dir: 'submitted', upstream_snapshot_keep: 42 })
  const persisted = {
    ...initial, log_level: 'WARNING', dump_requests: true, dump_dir: '/data/submitted',
    upstream_snapshot_keep: 42, debug_env_active: true,
  }
  d.receive(initial)
  d.receive(persisted)
  expect(d.form.value.upstream_snapshot_keep).toBe('17')
  expect(d.form.value.dump_requests).toBe(false)
  expect(d.form.value.dump_dir).toBe('submitted')
  d.receive(persisted, true)
  d.endSave()
  expect(d.form.value.dump_dir).toBe('/data/submitted') // Adopt the server-normalized directory.
  d.edit('dump_to_file', true) // Even after the PUT, before its parent GET.
  d.receive(persisted)
  expect(d.form.value).toEqual({
    level: 'ERROR', dump_requests: false, dump_to_file: true,
    dump_dir: '/data/submitted', upstream_snapshot_keep: '17',
  })
  expect(d.debugEnvActive.value).toBe(true)
})

test('a delayed receipt keeps changed reads but normalizes untouched submitted values', () => {
  const d = useLoggingDraft(initial)
  d.edit('dump_dir', 'relative')
  d.beginSave()
  d.receive({ ...initial, upstream_snapshot_keep: 55 })
  d.receive({ ...initial, upstream_snapshot_keep: 68, debug_env_active: true })
  expect(d.form.value.upstream_snapshot_keep).toBe('68')
  d.edit('dump_dir', 'another')
  d.edit('dump_dir', 'relative')
  d.receive({ ...initial, dump_dir: '/data/relative', upstream_snapshot_keep: 20 }, true)
  d.endSave()
  expect(d.form.value.dump_dir).toBe('/data/relative')
  expect(d.form.value.upstream_snapshot_keep).toBe('68')
  expect(d.debugEnvActive.value).toBe(true)
  // If those GETs in fact preceded the write, the post-save reload settles it.
  d.receive({ ...initial, dump_dir: '/data/relative', upstream_snapshot_keep: 20 })
  expect(d.form.value.upstream_snapshot_keep).toBe('20')
  expect(d.debugEnvActive.value).toBe(false)
})

test('a failed PUT leaves drafts retryable, but no longer protects a reverted clean field', () => {
  const d = useLoggingDraft(initial)
  d.edit('level', 'WARNING')
  d.edit('dump_dir', 'first')
  d.edit('upstream_snapshot_keep', '19')
  d.beginSave()
  d.edit('dump_dir', 'second')
  d.edit('upstream_snapshot_keep', '17')
  d.endSave() // No successful receipt or parent reload.
  d.receive({ ...initial, upstream_snapshot_keep: 52 })
  expect(d.form.value.upstream_snapshot_keep).toBe('52')
  expect(d.beginSave()).toEqual({ level: 'WARNING', dump_dir: 'second' })
})

test('intervening reads can confirm a submission and then move back to the original value', () => {
  const d = useLoggingDraft(initial)
  d.edit('upstream_snapshot_keep', '42')
  d.beginSave()
  d.receive({ ...initial, upstream_snapshot_keep: 42 })
  d.receive(initial)
  expect(d.form.value.upstream_snapshot_keep).toBe('17')
  d.receive({ ...initial, upstream_snapshot_keep: 42 }, true)
  d.endSave()
  expect(d.form.value.upstream_snapshot_keep).toBe('17')
})

test('post-submit edits matching an intervening read survive a different actual receipt/reload', () => {
  const d = useLoggingDraft(initial)
  d.edit('upstream_snapshot_keep', '42')
  d.beginSave()
  d.receive({ ...initial, upstream_snapshot_keep: 73 })
  d.edit('upstream_snapshot_keep', '73')
  d.receive({ ...initial, upstream_snapshot_keep: 42 }, true)
  d.endSave()
  // Even if the post-save reload fails, the explicit edit is still retryable.
  expect(d.beginSave()).toEqual({ upstream_snapshot_keep: 73 })
  d.endSave()
  d.receive({ ...initial, upstream_snapshot_keep: 42 })
  expect(d.form.value.upstream_snapshot_keep).toBe('73')
})

test('typing the original displayed value after a changed read is a new draft', () => {
  const d = useLoggingDraft(initial)
  d.edit('dump_dir', 'relative')
  d.beginSave()
  const latest = { ...initial, upstream_snapshot_keep: 73 }
  d.receive(latest)
  expect(d.form.value.upstream_snapshot_keep).toBe('73')
  d.edit('upstream_snapshot_keep', '17') // Previously displayed, not what is now shown.
  d.receive({ ...initial, dump_dir: '/data/relative' }, true)
  d.endSave()
  expect(d.form.value.upstream_snapshot_keep).toBe('17')
  d.receive({ ...latest, dump_dir: '/data/relative' })
  expect(d.form.value.upstream_snapshot_keep).toBe('17')
})

test('undoing to the current observed field, rather than the old submission, becomes clean', () => {
  const d = useLoggingDraft(initial)
  d.edit('level', 'WARNING')
  d.beginSave()
  d.receive({ ...initial, upstream_snapshot_keep: 73 })
  d.edit('upstream_snapshot_keep', '17')
  d.edit('upstream_snapshot_keep', '73')
  d.receive(initial, true)
  d.endSave()
  expect(d.form.value.upstream_snapshot_keep).toBe('73')
  d.receive({ ...initial, upstream_snapshot_keep: 93 })
  expect(d.form.value.upstream_snapshot_keep).toBe('93')
})

test('a pristine, undone or already confirmed edit produces no logging request', () => {
  const d = useLoggingDraft(initial)
  expect(d.beginSave()).toBeUndefined()
  d.edit('dump_to_file', true)
  d.edit('dump_to_file', false)
  expect(d.beginSave()).toBeUndefined()
  d.edit('dump_dir', '/data/other')
  d.receive({ ...initial, dump_dir: '/data/other' })
  expect(d.beginSave()).toBeUndefined()
})

test('effective settings stay out of disjoint writes; explicit false and zero are sent', () => {
  const effective = { ...initial, debug_env_active: true, dump_requests: true, dump_to_file: true }
  const d = useLoggingDraft(effective)
  d.edit('level', 'ERROR')
  expect(d.beginSave()).toEqual({ level: 'ERROR' })
  d.receive({ ...effective, log_level: 'ERROR' }, true)
  d.endSave()
  d.edit('dump_requests', false)
  d.edit('dump_to_file', false)
  d.edit('upstream_snapshot_keep', '0')
  expect(d.beginSave()).toEqual({ dump_requests: false, dump_to_file: false, upstream_snapshot_keep: 0 })
})

test('retention is validated only when edited, without losing drafts on validation failure', () => {
  const d = useLoggingDraft({ ...initial, upstream_snapshot_keep: 1001 })
  d.edit('level', 'WARNING')
  expect(d.beginSave()).toEqual({ level: 'WARNING' })
  d.endSave()
  for (const invalid of ['-1', '1002', 'invalid']) {
    d.edit('upstream_snapshot_keep', invalid)
    expect(() => d.beginSave()).toThrow('0-1000')
  }
  d.edit('upstream_snapshot_keep', '1000')
  expect(d.beginSave()).toEqual({ level: 'WARNING', upstream_snapshot_keep: 1000 })
})

test('fractional or incomplete retention never saves, even when Number rounds to an integer', () => {
  const d = useLoggingDraft(initial)
  d.edit('level', 'WARNING')
  for (const raw of [
    '-0.1', '1.5', '1000.9', '0.0000001', '1e-999', '-1e-400', '2.0000000000000001',
    '1000.00000000000001', '1001', '1e100000', '', '-', '+1', '1e', '17x', '0x11',
  ]) {
    d.inputSnapshotKeep(raw)
    expect(() => d.beginSave()).toThrow('0-1000')
    d.endSave()
    expect(d.form.value.upstream_snapshot_keep).toBe(raw)
  }
  d.inputSnapshotKeep('1e2')
  expect(d.beginSave()).toEqual({ level: 'WARNING', upstream_snapshot_keep: 100 })
})

test('exact retention equivalents stay clean, including during a save; clearing is explicit', () => {
  const d = useLoggingDraft(initial)
  for (const raw of ['17.0', '0017', '1700e-2', '.17e2']) {
    d.inputSnapshotKeep(raw)
    expect(d.beginSave()).toBeUndefined()
  }
  d.inputSnapshotKeep('1.000e3')
  expect(d.beginSave()).toEqual({ upstream_snapshot_keep: 1000 })
  d.inputSnapshotKeep('170e-1') // Later edit returns to the pre-save count.
  d.receive({ ...initial, upstream_snapshot_keep: 1000 }, true)
  d.endSave()
  expect(d.form.value.upstream_snapshot_keep).toBe('17')
  d.inputSnapshotKeep('-0.00')
  expect(d.beginSave()).toEqual({ upstream_snapshot_keep: 0 })
  d.endSave()
  d.inputSnapshotKeep('')
  expect(d.snapshotEdit.value).toEqual({ text: '', invalid: true, cleared: false })
  expect(() => d.beginSave()).toThrow('0-1000')
  d.inputSnapshotKeep(null) // Only a genuinely empty native input emits null.
  expect(d.snapshotEdit.value).toEqual({ text: '', invalid: true, cleared: true })
  expect(() => d.beginSave()).toThrow('0-1000')
  d.inputSnapshotKeep(defaultSnapshotKeep) // Reset is an explicit action, not a clear.
  expect(d.snapshotEdit.value).toEqual({ text: '10', invalid: false, cleared: false })
  expect(d.beginSave()).toEqual({ upstream_snapshot_keep: 10 })
})

test('a blank directory draft is never serialized or confirmed by an unset directory', () => {
  const d = useLoggingDraft({ ...initial, dump_dir: '' })
  d.edit('dump_requests', true)
  for (const text of ['', ' ', '\u0085', '　\t']) {
    d.edit('dump_dir', text)
    d.receive({ ...initial, dump_dir: '' })
    expect(() => d.beginSave()).toThrow('目录')
    expect(d.form.value.dump_dir).toBe(text)
  }
  d.edit('dump_dir', 'dumps')
  expect(d.beginSave()).toEqual({ dump_requests: true, dump_dir: 'dumps' })
})
