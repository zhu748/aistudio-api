import { ref, shallowRef, watch } from 'vue'
import { ApiError } from '@/api/client.ts'
import type { RequestRecord, ThoughtSignatureTrace } from '@/api/operations.ts'
import { useReadOwner } from '@/composables/useReadOwner.ts'
import { errorMessage } from '@/utils/errors.ts'

const isObject = (value: unknown) => value != null && typeof value === 'object' && !Array.isArray(value)
const optionalObject = (value: unknown) => value == null || isObject(value)
const text = (value: unknown) => typeof value === 'string'
const optionalText = (value: unknown) => value == null || text(value)
const millis = (value: unknown) => value == null || Number.isFinite(value)
const strings = (value: unknown) => Array.isArray(value) && value.every(text)
const rows = (value: unknown) => Array.isArray(value) && value.every(isObject)

// A trace is optional. When present, the signature tab reads these collections
// directly, even if it wasn't open when the record arrived.
function validTrace(trace: ThoughtSignatureTrace) {
  const { client_in, replay, upstream_out, upstream_in, client_out } = trace
  return rows(client_in?.items) && strings(client_in.sources)
    && rows(replay?.items) && strings(replay.miss_reasons)
    && rows(upstream_out?.items) && strings(upstream_out.fingerprints)
    && rows(upstream_in?.items) && strings(upstream_in.fingerprints) && isObject(upstream_in.by_carrier)
    && rows(client_out?.items) && strings(client_out.fingerprints)
    && strings(client_out.carriers) && strings(client_out.drop_reasons)
}

// Only a usable detail for the selected ID can replace the snapshot or
// signal producer completion to the other tabs. Don't walk captured bodies.
function validDetail(row: RequestRecord, id: string) {
  return row?.request_id === id && text(row.result) && row.result !== ''
    && Number.isFinite(row.started_at) && Number.isInteger(row.status_code) && typeof row.is_stream === 'boolean'
    && text(row.model) && text(row.account_id) && text(row.key_id) && text(row.path)
    && optionalText(row.proxy) && optionalText(row.signer) && text(row.error) && text(row.finish_reason)
    && optionalText(row.protocol) && optionalText(row.requested_model) && optionalText(row.account_name)
    && optionalText(row.stage) && optionalText(row.delivery_state)
    && millis(row.elapsed_ms) && millis(row.first_byte_ms) && millis(row.first_content_ms) && millis(row.first_thought_ms)
    && optionalObject(row.usage) && optionalObject(row.request_parameters) && optionalObject(row.effective_parameters)
    && Array.isArray(row.attempts) && row.attempts.every(a => Number.isInteger(a?.status_code)
      && (a.error_code == null || Number.isInteger(a.error_code))
      && Number.isFinite(a.elapsed_ms) && optionalText(a.account_id) && optionalText(a.proxy) && optionalText(a.error))
    && (row.events == null || (Array.isArray(row.events) && row.events.every(e => text(e?.stage)
      && text(e.message) && Number.isFinite(e.elapsed_ms) && optionalText(e.account_id))))
    && (row.thought_signature == null || validTrace(row.thought_signature))
}

export function useRequestDetailRecord(
  requestId: () => string,
  readDetail: (id: string, signal: AbortSignal) => Promise<RequestRecord>,
) {
  // Reads replace the entire record. Keep nested data plain for display and export.
  const record = shallowRef<RequestRecord | null>(null)
  const loading = ref(false)
  const error = ref('')
  const reads = useReadOwner()

  let pending: Promise<void> | undefined
  function load() {
    pending = readRecord()
    return pending
  }

  async function readRecord() {
    const id = requestId()
    if (!id) return
    const signal = reads.begin()
    if (!signal) return
    loading.value = true
    try {
      const next = await readDetail(id, signal)
      if (!reads.owns(signal)) return
      if (!validDetail(next, id)) {
        error.value = '请求详情数据不完整'
        return
      }
      record.value = next
      error.value = ''
    } catch (err) {
      if (!reads.owns(signal)) return
      // 只有详情接口的 404 表示当前快照已不存在；临时错误保留上次读到的记录。
      if (err instanceof ApiError && err.status === 404) record.value = null
      error.value = errorMessage(err, '详情加载失败')
    } finally {
      if (reads.owns(signal)) {
        reads.finish(signal)
        loading.value = false
      }
    }
  }

  function resetAndLoad() {
    reads.cancel()
    record.value = null
    error.value = ''
    if (requestId()) void load()
    else loading.value = false
  }

  watch(requestId, resetAndLoad, { immediate: true, flush: 'sync' })

  const initialRead = () => !record.value && loading.value ? pending : undefined
  return { record, loading, error, load, resetAndLoad, initialRead }
}
