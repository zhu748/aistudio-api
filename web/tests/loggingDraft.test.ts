import { expect, test } from 'bun:test'
import { useLoggingDraft } from '../src/components/settings/useLoggingDraft.ts'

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
  expect(sent.upstream_snapshot_keep).toBe('42')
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
  expect(d.beginSave()).toEqual({
    level: 'WARNING', dump_requests: false, dump_to_file: false,
    dump_dir: 'second', upstream_snapshot_keep: '52',
  })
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
  d.receive({ ...initial, upstream_snapshot_keep: 42 })
  expect(d.form.value.upstream_snapshot_keep).toBe('73')
})

test('typing the original submitted value after a changed read is a new draft', () => {
  const d = useLoggingDraft(initial)
  d.edit('dump_dir', 'relative')
  d.beginSave()
  const latest = { ...initial, upstream_snapshot_keep: 73 }
  d.receive(latest)
  expect(d.form.value.upstream_snapshot_keep).toBe('73')
  d.edit('upstream_snapshot_keep', '17') // Originally sent untouched, not what is now shown.
  d.receive({ ...initial, dump_dir: '/data/relative' }, true)
  d.endSave()
  expect(d.form.value.upstream_snapshot_keep).toBe('17')
  d.receive({ ...latest, dump_dir: '/data/relative' })
  expect(d.form.value.upstream_snapshot_keep).toBe('17')
})

test('undoing to the current observed field, rather than the old submission, becomes clean', () => {
  const d = useLoggingDraft(initial)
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
