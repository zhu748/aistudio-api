import { defineStore } from 'pinia'
import { computed, onScopeDispose, shallowReactive } from 'vue'
import { topModal } from '@/composables/modalScroll.ts'

interface ToastItem {
  readonly id: number
  readonly message: string
  readonly type: 'info' | 'success' | 'warning' | 'error'
  readonly layer: number
}

export const useToastStore = defineStore('toast', () => {
  // Items are immutable. Only queue membership and the modal layer change.
  const toasts = shallowReactive<ToastItem[]>([])
  // Don't bring an unrelated success into a newly opened confirmation.
  // Feedback produced inside can follow the user back out after it closes.
  const visible = computed(() => {
    const layer = topModal()?.layer ?? 0
    return toasts.filter(item => item.layer >= layer).reverse()
  })
  const timers = new Map<number, ReturnType<typeof setTimeout>>()
  let counter = 0
  onScopeDispose(clear)

  function clear() {
    for (const timer of timers.values()) clearTimeout(timer)
    timers.clear()
    toasts.length = 0
  }

  function notifier(type: ToastItem['type'], defaultDuration: number) {
    return (message: string, duration = defaultDuration) => {
      const id = ++counter
      // 堆积上限：批量操作失败 + 轮询错误叠加时避免 toast 无限刷屏
      if (toasts.length >= 5) remove(toasts[0]!.id)
      toasts.push({ id, message, type, layer: topModal()?.layer ?? 0 })
      if (duration > 0) timers.set(id, setTimeout(() => remove(id), duration))
    }
  }

  function remove(id: number) {
    clearTimeout(timers.get(id))
    timers.delete(id)
    const idx = toasts.findIndex((t) => t.id === id)
    if (idx !== -1) {
      toasts.splice(idx, 1)
    }
  }

  return {
    toasts,
    visible,
    success: notifier('success', 3000),
    error: notifier('error', 4000),
    warning: notifier('warning', 3500),
    info: notifier('info', 3000),
    remove,
    clear,
  }
})
