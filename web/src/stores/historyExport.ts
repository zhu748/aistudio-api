import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import { getTokenGeneration } from '@/api/client.ts'
import { operationsApi } from '@/api/operations.ts'
import { useReadOwner } from '@/composables/useReadOwner.ts'
import { errorMessage } from '@/utils/errors.ts'
import { downloadBlob } from '@/utils/requests.ts'
import { useAuthStore } from './auth.ts'
import { useToastStore } from './toast.ts'
import { watchStore } from './watchStore.ts'

// Navigation doesn't cancel a requested file. Keep one independent slot per
// action, never a queue of downloads or a cache of the last response.
function useDownloadSlot() {
  const auth = useAuthStore()
  const toast = useToastStore()
  const reads = useReadOwner()
  const active = ref('')
  watchStore([() => auth.token, () => auth.canAccess], () => {
    reads.cancel()
    active.value = ''
  })

  async function run<T>(
    id: string, read: (signal: AbortSignal) => Promise<T>, save: (response: T) => void, failure: string,
  ) {
    if (!id || !auth.canAccess || active.value) return
    const session = getTokenGeneration()
    const signal = reads.begin()
    if (!signal) return
    const current = () => reads.owns(signal) && getTokenGeneration() === session
    active.value = id
    try {
      const response = await read(signal)
      if (current()) save(response)
    } catch (err) {
      if (current()) toast.error(errorMessage(err, failure))
    } finally {
      if (reads.owns(signal)) {
        reads.finish(signal)
        active.value = ''
      }
    }
  }

  return { active, run }
}

export const useHistoryExport = defineStore('historyExport', () => {
  const toast = useToastStore()
  const list = useDownloadSlot()
  const client = useDownloadSlot()
  const upstream = useDownloadSlot()

  function start(params: URLSearchParams) {
    return list.run('list', signal => operationsApi.exportRequests(params, signal), response => {
      downloadBlob(response.blob, `requests-${new Date().toISOString().slice(0, 10)}.json`)
      if (response.truncated) {
        toast.warning(`导出不完整，已下载 ${response.count} / ${response.total} 条记录`)
      } else {
        toast.success(`已导出 ${response.count} / ${response.total} 条记录`)
      }
    }, '导出失败')
  }

  function downloadClient(id: string) {
    return client.run(id, signal => operationsApi.clientCaptureBlob(id, signal),
      blob => downloadBlob(blob, `${id}.client.json`), '客户端请求下载失败')
  }

  function downloadUpstream(id: string) {
    return upstream.run(id, signal => operationsApi.upstreamBlob(id, signal),
      blob => downloadBlob(blob, `${id}.upstream.json`), '快照下载失败')
  }

  return {
    pending: computed(() => !!list.active.value), start,
    clientId: client.active, upstreamId: upstream.active, downloadClient, downloadUpstream,
  }
})
