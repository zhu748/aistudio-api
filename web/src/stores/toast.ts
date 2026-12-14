import { defineStore } from 'pinia'
import { computed, onScopeDispose, ref } from 'vue'
import { topModal } from '@/composables/modalScroll.ts'

export interface ToastItem {
  id: number
  message: string
  type: 'info' | 'success' | 'warning' | 'error'
  duration?: number
  layer: number
}

export const useToastStore = defineStore('toast', () => {
  const toasts = ref<ToastItem[]>([])
  // Don't bring an unrelated success into a newly opened confirmation.
  // Feedback produced inside can follow the user back out after it closes.
  const visible = computed(() => {
    const layer = topModal()?.layer ?? 0
    return toasts.value.filter(item => item.layer >= layer).reverse()
  })
  const timers = new Map<number, ReturnType<typeof setTimeout>>()
  let counter = 0
  onScopeDispose(clear)

  function clear() {
    for (const timer of timers.values()) clearTimeout(timer)
    timers.clear()
    toasts.value = []
  }

  function show(message: string, type: ToastItem['type'] = 'info', duration = 3000) {
    const id = ++counter
    // 堆积上限：批量操作失败 + 轮询错误叠加时避免 toast 无限刷屏
    if (toasts.value.length >= 5) {
      remove(toasts.value[0]!.id)
    }
    toasts.value.push({ id, message, type, duration, layer: topModal()?.layer ?? 0 })

    if (duration > 0) {
      timers.set(id, setTimeout(() => remove(id), duration))
    }
  }

  function success(message: string, duration = 3000) {
    show(message, 'success', duration)
  }

  function error(message: string, duration = 4000) {
    show(message, 'error', duration)
  }

  function warning(message: string, duration = 3500) {
    show(message, 'warning', duration)
  }

  function info(message: string, duration = 3000) {
    show(message, 'info', duration)
  }

  function remove(id: number) {
    clearTimeout(timers.get(id))
    timers.delete(id)
    const idx = toasts.value.findIndex((t) => t.id === id)
    if (idx !== -1) {
      toasts.value.splice(idx, 1)
    }
  }

  return {
    toasts,
    visible,
    show,
    success,
    error,
    warning,
    info,
    remove,
    clear,
  }
})
