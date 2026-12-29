import { request, requestBlob } from './client.ts'
import type { LogEntry } from '@/types'
import type { RequestMetricsResponse } from '@/types/stats.ts'

export interface Attempt {
  error_code?: number
  account_id?: string
  proxy?: string
  status_code: number
  elapsed_ms: number
  error?: string
}

export interface ClientRequestCapture {
  source: 'client'
  method: string
  target: string
  http_version: string
  headers: [string, string][]
  body: string | null
  body_encoding: 'utf-8' | 'base64'
  body_bytes: number
  complete: boolean
  truncated: boolean
  preview_truncated?: boolean
}

export interface RequestPayload {
  sampled_running?: boolean
  available: boolean
  note: string
  payload?: {
    client_request?: ClientRequestCapture
    body?: unknown
    response_body?: unknown
    request_body_truncated?: boolean
    response_body_truncated?: boolean
  }
}

export interface ThoughtSignatureItem {
  carrier: string
  kind: 'real' | 'skip_sentinel' | 'invalid' | 'missing'
  len: number
  fp: string
  head: string
  source?: string
  call_id?: string
  call_name?: string
  turn_index?: number
  lead_call?: boolean
  note?: string
}

export interface ThoughtSignatureReplayItem {
  turn_index: number
  action: 'warm_hit' | 'cold_hit' | 'skip_fill' | 'conflict' | 'miss'
  fc_count: number
  restored_sigs: number
  reason?: string
  detail?: string
  continuation_reused?: boolean
}

export interface ThoughtSignatureTrace {
  protocol: string
  attempt: number
  client_in: {
    model_turns: number
    fc_total: number
    fc_signed: number
    fc_skip: number
    fc_missing: number
    fc_unsigned_lead_turns?: number
    thought_total: number
    thought_signed: number
    tail_signed: number
    other_signed: number
    dropped: number
    sources: string[]
    items: ThoughtSignatureItem[]
  }
  replay: {
    warm_hits: number
    cold_hits: number
    skip_fills: number
    misses: number
    conflicts: number
    continuation_reused: boolean
    miss_reasons: string[]
    items: ThoughtSignatureReplayItem[]
    total_turns?: number
    truncated?: boolean
  }
  upstream_out: {
    real_sigs: number
    skip_sigs: number
    fc_total: number
    /** 所有未带签名的 functionCall 数（兄弟 FC 本来就不签名，仅作计数） */
    fc_unsigned: number
    /** 首 FC 裸发的轮次：这才是「400 missing thought_signature」的风险口径 */
    fc_unsigned_lead_turns?: number
    continuation_sent: boolean
    fingerprints: string[]
    items: ThoughtSignatureItem[]
  }
  upstream_in: {
    total_sigs: number
    by_carrier: Record<string, number>
    cached_warm: boolean
    cached_cold: boolean
    cache_status: string
    cache_note: string
    fingerprints: string[]
    items: ThoughtSignatureItem[]
  }
  client_out: {
    total_sigs: number
    carriers: string[]
    dropped: number
    drop_reasons: string[]
    fingerprints: string[]
    items: ThoughtSignatureItem[]
  }
}

export interface RequestRecord {
  request_parameters?: Record<string, unknown>
  effective_parameters?: Record<string, unknown>
  first_content_ms?: number | null
  first_thought_ms?: number | null
  generation_ms?: number | null
  finished_at?: number
  delivery_state?: string | null
  protocol?: string
  requested_model?: string
  account_name?: string
  stage?: string
  events?: { stage: string; message: string; elapsed_ms: number; account_id?: string }[]
  thought_signature?: ThoughtSignatureTrace | null
  request_id: string
  started_at: number
  method: string
  path: string
  model: string
  account_id: string
  key_id: string
  proxy: string
  signer: string
  result: string
  error: string
  finish_reason: string
  status_code: number
  is_stream: boolean
  elapsed_ms: number | null
  first_byte_ms: number | null
  usage: Record<string, unknown>
  attempts: Attempt[]
}

export type RequestSummary = Pick<RequestRecord,
  'request_id' | 'started_at' | 'model' | 'account_id' |
  'key_id' | 'result' | 'status_code' | 'is_stream' |
  'elapsed_ms' | 'first_byte_ms' | 'delivery_state'
> & {
  requested_model: string | null
  protocol: string | null
  account_name: string | null
  stage: string | null
  attempt_count: number
  total_tokens: number | null
}

export interface Page<T> {
  items: T[]
  total: number
  page: number
  page_size: number
}

export interface LogPage extends Page<LogEntry> {
  source?: 'archive' | 'memory'
  positions?: string[]
  dropped?: number
  partial?: boolean
  sampled_running?: boolean
}

export interface ProxyAccount {
  account_id: string
  name: string
  enabled: boolean
  source: string
  proxy: string
}

export interface BridgeInstance {
  port: number
  uri: string
  alive: boolean
  started_at: number
}

export interface ProxyStatus {
  global_proxy: string
  signer: string
  bridge?: {
    available: boolean
    binary: string
    idle_minutes: number
    instances: BridgeInstance[]
  }
  accounts: ProxyAccount[]
}

export interface ProxyTestOptions {
  account_id?: string
  proxy_url?: string
}

export interface ProxyCheck {
  name: string
  ok: boolean
  elapsed_ms: number
  status_code?: number
  ip?: string
  error?: string
}

// A JSON reviver visits every value on the UI thread. Bound a second
// pass on dense snapshots by counting separators, including those in strings.
function withinPreviewBudget(text: string) {
  let offset = 0
  for (let i = 0; i < 32768; i++) {
    offset = text.indexOf(',', offset) + 1
    if (!offset) return true
  }
  return false
}

// Use original integer tokens only for display, never for numeric metadata.
function parseSnapshot(text: string) {
  const snapshot = JSON.parse(text)
  const up = snapshot?.upstream
  if (up?.wire_body == null || !/[[,:]\s*-?\d{16}/.test(text)) return snapshot

  const raw = (JSON as JSON & { rawJSON?: (source: string) => unknown }).rawJSON
  const supported = raw && JSON.parse('1', (_, __, context?: { source: string }) => context?.source) === '1'
  if (supported && withinPreviewBudget(text)) {
    try {
      up.wire_body = JSON.parse(text, (_, value, context?: { source?: string }) =>
        typeof value === 'number' && !Number.isSafeInteger(value) && context?.source && /^-?\d+$/.test(context.source)
          ? raw(context.source) : value,
      ).upstream.wire_body
      return snapshot
    } catch (error) {
      // Valid, deeply nested JSON can exceed the reviver's call stack.
      if (!(error instanceof RangeError)) throw error
    }
  }
  up.wire_body = '为避免大整数显示不准确，请点击「下载快照」查看原文。'
  return snapshot
}

function isJsonFile(blob: Blob) {
  return blob.size >= 2 && /^application\/json(?:;|$)/i.test(blob.type)
}

async function detailFile(id: string, kind: 'client' | 'upstream', signal?: AbortSignal) {
  const path = kind === 'client' ? 'payload?download=true' : 'upstream?download=1'
  const { blob, headers } = await requestBlob(`/api/requests/${encodeURIComponent(id)}/${path}`, {
    signal, expectedStatus: 200, timeoutMs: 60_000,
  })
  // Preview and download share a path. Only the download is an attachment;
  // success and error snapshots have different names on the gateway.
  const disposition = headers.get('Content-Disposition') ?? ''
  const match = /^attachment\s*;\s*filename\s*=\s*(?:"([^"]+)"|([^";\s]+))$/i.exec(disposition)
  const name = match?.[1] ?? match?.[2]
  const expected = name === `${id}.${kind}.json` || (kind === 'upstream' && name === `${id}.upstream.ok.json`)
  if (!expected || !isJsonFile(blob)) throw new Error('下载响应异常，未保存文件')
  return blob
}

function exportNumber(value: string | null) {
  if (!value || !/^\d+$/.test(value) || !Number.isSafeInteger(Number(value)))
    throw new Error('无法确认导出条数，未下载文件')
  return Number(value)
}

export const operationsApi = {
  metrics(params: URLSearchParams, signal?: AbortSignal) {
    return request<RequestMetricsResponse>(`/api/requests/stats?${params}`, { signal })
  },
  active(signal?: AbortSignal) {
    return request<{ items: RequestSummary[]; total: number }>('/api/requests/active?summary=true', { signal })
  },
  options(signal?: AbortSignal) {
    return request<{
      models: string[]
      keys: string[]
      key_names: Record<string, string>
      accounts: { id: string; name: string }[]
      history_days: number
      history_max_rows?: number
      enabled: boolean
    }>('/api/requests/options', { signal })
  },
  detail(id: string, signal?: AbortSignal) {
    return request<RequestRecord>(`/api/requests/${encodeURIComponent(id)}`, { signal })
  },
  payload(id: string, signal?: AbortSignal) {
    return request<RequestPayload>(
      `/api/requests/${encodeURIComponent(id)}/payload?preview=true`, { signal },
    )
  },
  clientCaptureBlob(id: string, signal?: AbortSignal) {
    return detailFile(id, 'client', signal)
  },
  upstream(id: string, signal?: AbortSignal) {
    return request<{
      sampled_running?: boolean
      available?: boolean
      note?: string
      success?: boolean
      captured_at?: string
      upstream?: {
        url: string
        method: string
        headers: Record<string, string>
        wire_body: unknown
        body_bytes: number
      }
      proxy?: string | null
      response?: {
        status: number
        body: string
        body_complete?: boolean
        body_encoding?: string
        body_capture_reason?: string
      }
    }>(`/api/requests/${encodeURIComponent(id)}/upstream`, { signal }, parseSnapshot)
  },
  upstreamBlob(id: string, signal?: AbortSignal) {
    return detailFile(id, 'upstream', signal)
  },
  upstreamSnapshotStats(signal?: AbortSignal) {
    return request<{
      success: number
      error: number
      bytes: number
      keep: number
    }>('/api/requests/upstream-snapshots', { signal })
  },
  clearUpstreamSnapshots(scope: 'all' | 'success') {
    return request<{
      ok: boolean
      scope: string
      removed: { success: number; error: number }
    }>(`/api/requests/upstream-snapshots?scope=${scope}`, { method: 'DELETE' })
  },
  requests(params: URLSearchParams, signal?: AbortSignal) {
    const query = new URLSearchParams(params)
    query.set('summary', 'true')
    return request<Page<RequestSummary>>(`/api/requests?${query}`, { signal })
  },
  async exportRequests(params: URLSearchParams, signal?: AbortSignal) {
    const query = new URLSearchParams(params)
    query.set('items_only', 'true')
    const { blob, headers } = await requestBlob(`/api/requests/export?${query}`, {
      signal,
      expectedStatus: 200,
      timeoutMs: 60_000,
    })
    // Never announce a missing receipt as a successful 0/0 download.
    // Keep the file as a Blob instead of parsing a second copy in memory.
    const count = exportNumber(headers.get('X-AIStudio-Export-Count'))
    const total = exportNumber(headers.get('X-AIStudio-Export-Total'))
    if (count > total || !isJsonFile(blob))
      throw new Error('导出响应异常，未下载文件')
    return {
      blob, count, total,
      truncated: headers.get('X-AIStudio-Export-Truncated') === 'true' || count < total,
    }
  },
  clearRequests() {
    return request<{ removed: number }>('/api/requests', { method: 'DELETE', timeoutMs: 90_000 })
  },
  logs(params: URLSearchParams, signal?: AbortSignal) {
    const query = new URLSearchParams(params)
    query.set('items_only', 'true')
    return request<LogPage>(`/api/logs/history?${query}`, { signal })
  },
  proxies(signal?: AbortSignal) {
    return request<ProxyStatus>('/api/proxies', { signal })
  },
  saveProxy(proxy_url: string) {
    return request<{ note: string }>('/api/proxies/global', {
      method: 'PUT',
      body: JSON.stringify({ proxy_url }),
    })
  },
  testProxy(options: ProxyTestOptions = {}, signal?: AbortSignal) {
    return request<{ proxy: string; effective_proxy?: string; checks: ProxyCheck[] }>(
      '/api/proxies/test',
      {
        signal,
        method: 'POST',
        body: JSON.stringify(options),
      },
    )
  },
}
