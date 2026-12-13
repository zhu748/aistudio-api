import { ref } from 'vue'

export interface ConfirmOptions {
  title?: string
  message: string
  confirmText?: string
  cancelText?: string
  variant?: 'danger' | 'warning' | 'primary'
}

const isOpen = ref(false)
const options = ref<ConfirmOptions>({
  title: '操作确认',
  message: '',
  confirmText: '确认',
  cancelText: '取消',
  variant: 'danger',
})

let resolveFn: ((value: boolean) => void) | null = null

export function useConfirm() {
  function confirm(opts: ConfirmOptions | string): Promise<boolean> {
    if (resolveFn) {
      resolveFn(false)
      resolveFn = null
    }

    const config = typeof opts === 'string' ? { message: opts } : opts
    options.value = {
      title: config.title || '操作确认',
      message: config.message,
      confirmText: config.confirmText || '确认执行',
      cancelText: config.cancelText || '取消',
      variant: config.variant || 'danger',
    }

    isOpen.value = true
    return new Promise<boolean>((resolve) => {
      resolveFn = resolve
    })
  }

  function finish(confirmed: boolean) {
    isOpen.value = false
    const resolve = resolveFn
    resolveFn = null
    resolve?.(confirmed)
  }

  return {
    isOpen,
    options,
    confirm,
    handleConfirm: () => finish(true),
    handleCancel: () => finish(false),
  }
}
