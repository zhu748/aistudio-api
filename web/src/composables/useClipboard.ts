import { onUnmounted, ref } from 'vue'
import { useToastStore } from '@/stores/toast.ts'

// All copy controls write the same system clipboard. Only the latest may retry.
let latestAttempt = 0

/**
 * 复制文本到剪贴板，并在 2 秒内记录“已复制”的键；
 * 同一键重复触发时重置计时。
 */
export function useClipboard() {
  const toast = useToastStore()
  const copied = ref<string | number | null>(null)
  // 计时器放在实例作用域：模块级共享会让两个组件互相取消对方的复位计时，
  // 先复制的那个「已复制」高亮会永久残留。
  let timer: ReturnType<typeof setTimeout> | undefined
  let active = true

  /**
   * 非安全上下文兜底：管理面板常以 http://<服务器IP>:8080 访问，
   * navigator.clipboard 在非 secure context 下是 undefined（不是权限问题），
   * 退化为隐藏 textarea + execCommand('copy')。
   */
  function legacyCopy(text: string, source: Element | null): boolean {
    let ta: HTMLTextAreaElement | undefined
    try {
      ta = document.createElement('textarea')
      ta.value = text
      ta.setAttribute('readonly', '')
      ta.style.position = 'fixed'
      ta.style.opacity = '0'
      document.body.appendChild(ta)
      ta.focus({ preventScroll: true })
      if (document.activeElement !== ta) return false
      ta.select()
      return document.activeElement === ta && document.execCommand('copy')
    } catch {
      return false
    } finally {
      const restore = ta && document.activeElement === ta
      ta?.remove()
      // Don't override a focus change made by a copy or blur handler.
      if (restore && document.activeElement === document.body && source instanceof HTMLElement &&
        source.isConnected && !source.matches(':disabled')) {
        source.focus({ preventScroll: true })
      }
    }
  }

  async function copy(text: string, key: string | number, message = '已复制到剪贴板') {
    const current = ++latestAttempt
    const source = document.activeElement
    let ok = false
    let unsupportedContext = false
    if (navigator.clipboard && typeof navigator.clipboard.writeText === 'function') {
      try {
        await navigator.clipboard.writeText(text)
        ok = true
      } catch {
        // Fall through to the legacy copy path.
      }
    } else {
      unsupportedContext = true
    }
    // Permission prompts can outlive the action. Don't replay a stale write
    // or even briefly blur a field the user has since started editing.
    if (!active || current !== latestAttempt) return
    if (!ok && document.activeElement === source) ok = legacyCopy(text, source)
    if (!ok) {
      toast.error(
        unsupportedContext
          ? '复制失败：当前为 HTTP 环境，请改用 HTTPS 或 localhost 访问面板后复制'
          : '复制失败，浏览器可能拒绝了剪贴板权限',
      )
      return
    }
    copied.value = key
    toast.success(message)
    clearTimeout(timer)
    timer = setTimeout(() => {
      if (copied.value === key) copied.value = null
    }, 2000)
  }

  onUnmounted(() => {
    active = false
    clearTimeout(timer)
  })

  return { copied, copy }
}
