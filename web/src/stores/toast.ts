import { defineStore } from 'pinia'
import { onScopeDispose, ref } from 'vue'

export interface ToastItem {
  id: number
  message: string
  type: 'info' | 'success' | 'warning' | 'error'
  duration?: number
}

export const useToastStore = defineStore('toast', () => {
  const toasts = ref<ToastItem[]>([])
  const timers = new Map<number, ReturnType<typeof setTimeout>>()
  let counter = 0
  onScopeDispose(() => {
    for (const timer of timers.values()) clearTimeout(timer)
    timers.clear()
  })

  function show(message: string, type: ToastItem['type'] = 'info', duration = 3000) {
    const id = ++counter
    // 堆积上限：批量操作失败 + 轮询错误叠加时避免 toast 无限刷屏
    if (toasts.value.length >= 5) {
      remove(toasts.value[0]!.id)
    }
    toasts.value.push({ id, message, type, duration })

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
    show,
    success,
    error,
    warning,
    info,
    remove,
  }
})
