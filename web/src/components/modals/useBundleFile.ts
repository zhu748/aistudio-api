import { computed, ref, shallowRef } from 'vue'
import type { ImportBundleRequest } from '@/types'

type SelectedFile = Pick<File, 'name' | 'size'> & (
  | { status: 'reading'; reader: FileReader }
  | { status: 'failed'; message: string }
  | { status: 'ready'; content: string; count: number | null }
)

function previewCount(content: string): number | null {
  try {
    const parsed = JSON.parse(content)
    if (Array.isArray(parsed)) {
      const isCookie = (row: unknown) => row !== null && typeof row === 'object'
        && !('cookies' in row) && 'name' in row && typeof row.name === 'string'
        && 'value' in row && typeof row.value === 'string'
      if (parsed.length && parsed.every(isCookie)) return 1
      // An ambiguous mix isn't a reliable account-count preview. Submit the original file.
      return parsed.some(isCookie) ? null : parsed.length
    }
    if (Array.isArray(parsed.cookies)) return 1
    const list = parsed.accounts || parsed.profiles || []
    return Array.isArray(list) ? list.length : 1
  } catch {
    // 预览不是导入校验；非空原文仍由服务端解析，并返回原有的详细错误。
    return null
  }
}

export function useBundleFile() {
  const selectedFile = shallowRef<SelectedFile | null>(null)
  const localFilePath = ref('')
  const filePayload = computed<ImportBundleRequest | null>(() => {
    const file = selectedFile.value
    if (file) return file.status === 'ready' ? { content: file.content } : null
    const path = localFilePath.value.trim()
    return path ? { file_path: path } : null
  })

  function clearSelectedFile() {
    const old = selectedFile.value
    selectedFile.value = null
    if (old?.status === 'reading') old.reader.abort()
  }

  function selectFile(file?: File) {
    clearSelectedFile()
    if (!file) return

    const reader = new FileReader()
    const info = { name: file.name, size: file.size }
    const pending = { ...info, status: 'reading' as const, reader }
    selectedFile.value = pending

    function fail(message: string) {
      if (selectedFile.value === pending) selectedFile.value = { ...info, status: 'failed', message }
    }
    const readFailed = () => fail('文件读取失败，请重新选择')
    reader.onerror = reader.onabort = readFailed
    reader.onload = (e) => {
      if (selectedFile.value !== pending) return
      const result = e.target?.result
      const content = typeof result === 'string' ? result.trim() : ''
      if (!content) {
        fail('文件内容为空，请重新选择')
        return
      }
      selectedFile.value = { ...info, status: 'ready', content, count: previewCount(content) }
    }
    try {
      reader.readAsText(file)
    } catch {
      readFailed()
    }
  }

  return { selectedFile, localFilePath, filePayload, selectFile, clearSelectedFile }
}
